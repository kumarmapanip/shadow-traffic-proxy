# shadowproxy

A shadow-traffic proxy for validating a candidate LLM against a primary.
Client traffic is served **synchronously** by the primary endpoint, while a
**decoupled background request** replays the same payload to the candidate.
When the shadow completes, both outputs are compared and mismatches are
logged with their full payloads.

## Architecture

```
                         ┌────────────────────────────────────────────────┐
                         │                    proxy                       │
                         │                                                │
   client ──POST /v1──▶  │  handler                                       │
   (chat/completions)    │    │                                           │
                         │    ├─ sync path ──────────────▶ primary LLM ─┐ │
                         │    │    (client's request ctx)               │ │
                         │    │ ◀────────────── primary response ───────┘ │
                         │    │                                           │
   client ◀──response──  │    │   return status + body to client          │
                         │    │                                           │
                         │    └─ fire goroutine (detached ctx + timeout)  │
                         │         │                                       │
                         │         ▼                                       │
                         │       shadow ─────────────────▶ candidate LLM   │
                         │         │                                       │
                         │         ▼                                       │
                         │   extract JSON (both outputs)                   │
                         │         │                                       │
                         │         ▼                                       │
                         │   semantic compare ──equal?── yes ─▶ IncMatch   │
                         │         │ no                                    │
                         │         ▼                                       │
                         │   slog.WARN both payloads + IncMismatch         │
                         │                                                │
   GET /metrics ────────▶ │  {total, matches, mismatches, errors, rate}   │
                         └────────────────────────────────────────────────┘
```

- **Synchronous return path**: the handler forwards the request body to the
  primary and relays status, content type and body back to the client. The
  only shadow-related work on this path is a goroutine spawn (~microseconds),
  so client-visible latency is exactly the primary's latency.
- **Decoupled background context**: the shadow goroutine re-roots the
  request context, so it survives the client disconnecting and gets its own
  independent timeout. See "How the background task is decoupled" below.

## Layout

```
cmd/proxy/main.go           wiring: env config, routes, graceful shutdown
cmd/mockllm/main.go         configurable mock LLM (delay + fixed payload)
internal/proxy/             handler, decoupled shadow, comparison
internal/extract/           JSON extraction from messy model output
internal/compare/           semantic JSON comparison
internal/metrics/           atomic counters + /metrics endpoint
.github/workflows/ci.yml    build, vet, gofmt, tests with -race
```

## Quickstart

Requires Go 1.21+ (uses `context.WithoutCancel`; developed on Go 1.26).

```sh
go build ./...

# terminal 1 — fast primary
go run ./cmd/mockllm -addr :9001 -name primary -delay 50ms \
  -payload '{"answer": 1}'

# terminal 2 — slow candidate that wraps its JSON in a markdown fence
go run ./cmd/mockllm -addr :9002 -name candidate -delay 2s \
  -payload '```json
{"answer": 2}
```'

# terminal 3 — the proxy
go run ./cmd/proxy
```

Send traffic:

```sh
time curl -X POST localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' -d '{"prompt":"hello"}'
# → {"answer": 1} in ~60ms even though the candidate takes 2s

curl localhost:8080/metrics
# → {"total":1,"matches":0,"mismatches":1,"errors":0,"match_rate_pct":0}
```

and the proxy log shows:

```
level=WARN msg="shadow mismatch" request_id=... primary="{\"answer\":1}" candidate="{\"answer\":2}"
```

## Configuration

All via environment variables:

| Variable         | Default                                          | Meaning                        |
|------------------|--------------------------------------------------|--------------------------------|
| `LISTEN_ADDR`    | `:8080`                                          | proxy listen address           |
| `PRIMARY_URL`    | `http://localhost:9001/v1/chat/completions`      | synchronous upstream           |
| `CANDIDATE_URL`  | `http://localhost:9002/v1/chat/completions`      | shadow upstream                |
| `SHADOW_TIMEOUT` | `10s`                                            | deadline for the shadow call   |
| `MAX_SHADOWS`    | `100`                                            | max concurrent in-flight shadows (excess dropped) |

## How the background task is decoupled

An HTTP handler's `r.Context()` is cancelled as soon as the handler returns
or the client connection drops — so a shadow goroutine that inherited it
would be killed before finishing, and could never outlive a slow candidate.

The proxy decouples the shadow in three steps
(`internal/proxy/proxy.go:runShadow`):

```go
ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), s.cfg.ShadowTimeout)
```

1. `context.WithoutCancel(reqCtx)` keeps context **values** (request/trace
   IDs) but drops **cancellation** — the shadow no longer dies with the
   client connection.
2. `context.WithTimeout(..., ShadowTimeout)` gives the shadow its own
   deadline, independent of how quickly the client got its response.
3. A `sync.WaitGroup` tracks in-flight shadows; on SIGTERM the server
   drains in **strict order** — first in-flight handlers (`Shutdown`), then
   in-flight shadows (`s.Wait`) — because a handler may launch its shadow at
   any point until it returns (`cmd/proxy/main.go:run`).

Shadow traffic is also capped: `launchShadow` acquires a semaphore slot
before spawning, and when the cap (`MAX_SHADOWS`) is reached the shadow is
**dropped** (counted in metrics) rather than queued — shadow traffic is
best-effort and must never backpressure the client path or pile up
connections against the candidate.

Because the shadow is launched with a single `go` statement after the
primary answers and before the response is written, candidate latency and
failures cannot reach the client. This is proven by
`TestPrimaryLatencyUnaffectedBySlowCandidate` (50ms primary vs 1200ms
candidate; the response returns in well under 1s and the mismatch is still
logged) and `TestShadowSurvivesCancelledRequestContext` (shadow completes
on an already-cancelled request context).

## Output comparison

- **Extraction** (`internal/extract`): pulls the first JSON value out of raw
  model output — tries the whole output, then a leading ```` ``` ```` markdown
  fence, then the first balanced `{...}`/`[...]` region (string- and
  escape-aware). Returns it compacted.
- **Comparison** (`internal/compare`): semantic, not textual — object key
  order and whitespace are ignored; array order and number formatting are
  significant (`1` ≠ `1.0`, large integers keep full precision via
  `UseNumber`).
- **Outcomes are three-way**: *match*, *mismatch* (both extracted, differ →
  WARN log with both payloads), *error* (candidate down/timeout or
  unextractable output → WARN log, counted separately and excluded from the
  match rate). Comparisons only run when the primary answered 2xx — an
  upstream error body versus a model answer is noise, not a mismatch.

## Metrics

`GET /metrics` returns JSON:

```json
{"total": 10, "matches": 7, "mismatches": 2, "errors": 1, "dropped": 0, "match_rate_pct": 77.78}
```

`match_rate_pct = matches / (matches + mismatches) * 100`; errored or
dropped comparisons never reached a verdict and are excluded.

## Deliberate engineering decisions

- **No `http.Client.Timeout`**: the primary call is bounded by the *client's*
  request context — the caller decides how long to wait, which is the usual
  contract for a proxy. The shadow call is bounded by `SHADOW_TIMEOUT`.
- **Tuned transport**: `MaxIdleConnsPerHost: 100` (default 2) since all
  traffic funnels to two upstreams; the default would churn connections
  under concurrent load.
- **Header forwarding**: client request headers (e.g. `Authorization`) are
  forwarded to both upstreams, and upstream response headers are relayed to
  the client; hop-by-hop headers and `Content-Length` are excluded per
  RFC 9110.
- **Request-ID hygiene**: a client-supplied `X-Request-ID` is only trusted
  if it is ≤64 chars of `[a-zA-Z0-9-_.]`; otherwise a fresh ID is generated.
- **Shadow concurrency cap**: excess shadows are dropped and counted, never
  queued (see above).
- **Graceful shutdown ordering**: handlers drain before shadows
  (`cmd/proxy/main.go:run`), closing the race where a shadow launched by a
  still-running handler could outlive the drain.

## Testing

```sh
go test ./... -race -count=1
```

- Unit tests: JSON extraction (fences, prose, braces in strings, unbalanced
  input) and semantic comparison (key order, number formatting, precision).
- Integration tests: primary latency unaffected by a slow candidate, shadow
  surviving a cancelled request context, shadow concurrency cap and drop
  accounting, header forwarding/relaying, non-2xx comparison gating,
  request-ID sanitization, candidate-down and primary-down behaviour,
  match/mismatch accounting.
- Shutdown regression test (`cmd/proxy/main_test.go`): SIGTERM mid-request
  must still answer the in-flight request and drain its shadow before
  `run` returns.

CI (`.github/workflows/ci.yml`) runs gofmt, `go vet`, build and the full
test suite with the race detector on every push and pull request.
