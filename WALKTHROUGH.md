# Walkthrough — shadowproxy

Speaker prep for a ~40 minute architecture and design review. Timings are
suggestions; the demo and the shutdown-race story are the two moments to
land.

---

## Part 1 — Framing (3 min)

**What the problem is**: A shadow-traffic proxy for safe model validation.
Clients get answers synchronously from a trusted primary LLM. Every request
is *also* replayed in the background to a candidate model, and the two
outputs are compared — mismatches are logged for offline analysis. The
candidate can be slow, down, or divergent; the client must never know it
exists.

**The one-sentence architecture**: The hot path does exactly one upstream
call and one goroutine spawn; everything else — candidate call, JSON
extraction, comparison, logging, metrics — happens off-path in a decoupled
context.

**The three hard problems the brief is really testing**:

1. *Context lifetime* — a Go handler's `r.Context()` dies when the handler
   returns or the client disconnects. Naively passing it to the shadow
   goroutine means shadows get killed. This is the core Go skill being
   probed.
2. *Messy real-world output* — LLMs wrap JSON in prose and markdown fences,
   so "compare outputs" is really "extract, normalize, then compare
   semantically."
3. *Proof, not claims* — the brief asks for tests that *demonstrate*
   latency isolation, plus CI, docs, and a metrics extension.

---

## Part 2 — Architecture and request flow (8 min)

Walk the README diagram, then trace one request end to end:

```
client → POST /v1/chat/completions → cmd/proxy/main.go mux
  → proxy.Server.ServeHTTP
      1. io.ReadAll(body)              — body is a one-shot stream; read once
      2. reqID = sanitizeRequestID(...) — trust-but-verify client header
      3. primary = s.call(r.Context(), PrimaryURL, body, r.Header)   ← SYNC
         on error → 502 to client, no shadow fired
      4. if primary.status is 2xx → s.launchShadow(...)              ← microseconds
      5. copyHeaders + WriteHeader + Write → client is DONE here
  → (concurrently, possibly after connection closed)
    runShadow
      6. ctx = WithTimeout(WithoutCancel(reqCtx), ShadowTimeout)     ← decouple
      7. candidate = s.call(ctx, CandidateURL, ...)  (on error → IncError, stop)
      8. extract.JSON(primary.body) / extract.JSON(candidate.body)   (on error → IncError)
      9. compare.Equal → match (IncMatch, INFO) or mismatch (IncMismatch, WARN both payloads)
  → GET /metrics → metrics.Snapshot() from atomic counters
```

**Key talking points on the flow:**

- *Why the shadow fires after the primary answers, not in parallel.* The
  client waits only for the primary either way, so parallel firing buys
  nothing for latency — and this ordering gives two free wins: a failed
  primary cleanly means "no shadow," and the primary's response body is
  passed to the goroutine as a plain argument instead of needing a channel.
  The only shadow cost on the hot path is a goroutine spawn.
- *Why read the body once.* `r.Body` is a one-shot stream; we read it into
  a `[]byte` and hand `bytes.NewReader` copies to both upstream calls.
- *Why the 2xx gate.* LLM error bodies are usually JSON
  (`{"error": {...}}`) — they'd extract successfully and pollute the
  mismatch count with "error page vs answer" noise. Added after review
  feedback.

---

## Part 3 — File-by-file (10 min)

### `cmd/proxy/main.go` — wiring and lifecycle

- Reads env config (`LISTEN_ADDR`, `PRIMARY_URL`, `CANDIDATE_URL`,
  `SHADOW_TIMEOUT`, `MAX_SHADOWS`), builds the mux with Go 1.22 method
  patterns (`"POST /v1/chat/completions"`, `"GET /metrics"`,
  `"GET /healthz"`).
- Signal handling converts SIGTERM/SIGINT into a `stop` channel.
- **`run()` — the shutdown-ordering fix.** The original version had a race:
  `http.Server.Serve` returns `ErrServerClosed` the *instant* `Shutdown`
  closes listeners — it does not wait for handlers. Old code then hit
  `s.Wait()` while a handler could still be mid-primary-call, before its
  `wg.Add(1)`. Wait returned, process exited, shadow lost. Reproduced live:
  SIGTERM during a 3s primary call killed the in-flight request.
- The fix: the shutdown goroutine sends `Shutdown`'s result on a channel;
  `run` blocks on it *before* `s.Wait()`. `Shutdown` returning guarantees
  all handlers finished, which guarantees every shadow was launched, which
  makes the WaitGroup count complete. Order: **handlers first, then
  shadows.** Regression test: `cmd/proxy/main_test.go`.

### `internal/proxy/proxy.go` — the graded core

- `Config` / `NewServer` — upstream URLs, `ShadowTimeout`, `MaxShadows`.
  Builds the HTTP client with a **tuned transport**
  (`MaxIdleConnsPerHost: 100`; Go's default of 2 would churn connections
  since all traffic funnels to two upstreams) and **deliberately no
  `Client.Timeout`** — the primary call is bounded by the *client's*
  context (the caller decides how long to wait; standard proxy contract),
  the shadow by `ShadowTimeout`. Called out in review as an omission; now
  a stated decision in code and README.
- `ServeHTTP` — the synchronous path described above.
- `launchShadow` — semaphore acquire (`s.sem`, capacity `MaxShadows`),
  **non-blocking**: if full, drop the shadow, `IncDropped`, WARN log. Why
  drop and not queue: shadow traffic is best-effort; queuing would let a
  slow candidate accumulate unbounded goroutines and pending connections —
  precisely the system you're trying not to hurt. Then `wg.Add(1)` +
  `go runShadow`. (This method also absorbed a review nit: Add and spawn
  now live in one place, shared by handler and tests.)
- `runShadow` — the decoupling itself:

  ```go
  ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), s.cfg.ShadowTimeout)
  ```

  `WithoutCancel` (Go 1.21) keeps context **values** — request IDs still
  propagate — while dropping **cancellation**; `WithTimeout` then gives the
  shadow its own deadline. Better than `context.Background()`: same
  decoupling, but observability survives.
- `call` — shared upstream POST helper: builds the request on the given
  context, forwards headers, reads the bounded response body.
- `copyHeaders` — forwards client headers (`Authorization` — a real LLM
  endpoint needs it day one) to both upstreams and relays upstream response
  headers to the client, excluding hop-by-hop headers and `Content-Length`
  per RFC 9110. Added after review.
- `sanitizeRequestID` — client-supplied `X-Request-ID` kept only if ≤64
  chars of `[a-zA-Z0-9-_.]`, else regenerated. Guards spoofed/oversized IDs
  in logs. (`slog` already escapes newlines, so this is hygiene, not
  injection defense — good nuance to volunteer.)

### `internal/extract/extract.go` — the parsing problem

`JSON(output)` tries three strategies in order and returns compacted JSON:

1. The whole output as-is (`json.Valid` + `json.Compact`) — clean
   responses.
2. Content of a leading ` ``` ` fence (`stripFence`) — the common
   ` ```json ` wrapper.
3. The first balanced `{...}`/`[...]` region (`balanced`) — prose around
   the payload. The scanner is **string- and escape-aware**: it tracks
   whether it's inside a `"..."` and handles `\"`, so braces inside string
   values don't corrupt depth counting.

Falls through to a wrapped `ErrNoJSON`. Pure function → trivially
unit-testable, which is exactly what the brief asked for.

### `internal/compare/compare.go` — semantic equality

`Equal` decodes both documents with `UseNumber` and re-marshals —
`encoding/json` sorts map keys, so equal documents produce identical bytes.
Consequences, all deliberate: key order and whitespace ignored; **array
order matters**; **number formatting matters** (`1` ≠ `1.0`); and
`UseNumber` means huge integers never go through float64, so no precision
loss. Never byte-compare raw text.

### `internal/metrics/metrics.go` — the extension

`atomic.Int64` counters, no locks. Four outcomes: `matches`, `mismatches`,
`errors`, `dropped`. `Snapshot()` computes
`match_rate_pct = matches/(matches+mismatches)*100` — errors and drops are
excluded because they never reached a verdict; that's what makes the rate
honest. `ServeHTTP` renders the snapshot as JSON.

### `cmd/mockllm/main.go` — deterministic upstreams

One binary run twice (primary on :9001, candidate on :9002). Flags:
`-delay` (simulates latency — the lever that proves decoupling), `-payload`
(raw text, so you can return fenced/prose-wrapped output and exercise the
extractor), `-name`, `-addr`. It honors client cancellation during the
delay like a real server. Fixed payloads mean deterministic scenarios — no
API keys, no cost, no flakiness in a screening context.

### Support files

- `.github/workflows/ci.yml` — gofmt check, `go vet`, build, full test
  suite with `-race` on push/PR. Go version read from `go.mod`.
- `README.md` — diagram, quickstart, config table, decoupling explanation,
  and a "Deliberate engineering decisions" section.
- `go.mod` — **zero dependencies**, stdlib only. Worth saying out loud:
  everything here is stdlib (slog, atomic, context, ServeMux patterns).

---

## Part 4 — Expectations → where they're addressed (4 min)

| Requirement | Where |
|---|---|
| Synchronous primary | `ServeHTTP` sync path (`internal/proxy/proxy.go`) |
| Async shadow surviving connection close | `launchShadow`/`runShadow` + `WithoutCancel` (`proxy.go`) |
| Mismatch logging with clean JSON | `extract.JSON` + `compare.Equal` + WARN log in `runShadow` |
| Architecture flow diagram | `README.md` |
| Context management proof | `TestPrimaryLatencyUnaffectedBySlowCandidate`, `TestShadowSurvivesCancelledRequestContext` |
| Unit tests (extraction/comparison) | `extract_test.go` (13 cases), `compare_test.go` (10) |
| Integration tests (primary stays fast) | `proxy_test.go` |
| CI/CD | `.github/workflows/ci.yml` |
| Documentation | `README.md` |
| `/metrics` extension (match rate) | `internal/metrics` + route in `main.go` |

---

## Part 5 — Test cases and the "why" behind each (6 min)

**Extraction (13 cases)** — one per realistic LLM output shape: clean
object/array; fenced with/without language tag; prose before/after; prose +
fence combined; braces inside strings; escaped quotes inside strings; deep
nesting; fence containing invalid JSON falling back to balanced slicing;
and the failure modes — empty, whitespace, no JSON, unbalanced,
unterminated string swallowing a brace, mismatched brackets. The error
cases matter as much as the happy paths: they define what "cannot compare"
means.

**Comparison (10)** — key order, whitespace, nested equality, array order
significance, `1` vs `1.0`, large-integer precision, different values, type
mismatch (string vs number), and invalid input on either side (must return
false, never panic).

**Metrics (2)** — snapshot arithmetic including the rate formula with
errors/drops excluded, and the HTTP handler emitting valid JSON.

**Proxy integration (9)** — each maps to a claim in the design:

- `TestPrimaryLatencyUnaffectedBySlowCandidate` — *the* graded proof: 50ms
  primary vs 1200ms candidate; asserts response <1s, correct body, then
  drains and asserts the mismatch was logged with both payloads. This test
  IS the "context management" deliverable.
- `TestShadowSurvivesCancelledRequestContext` — runs the shadow on an
  already-cancelled context; deterministic proof of `WithoutCancel`.
- `TestShadowConcurrencyCap` — `MaxShadows: 1`, candidate blocked on a gate
  channel; first shadow holds the slot, second is dropped; asserts
  `dropped:1, mismatches:1`.
- `TestHeadersForwardedAndRelayed` — auth header must reach the primary,
  `X-Model` response header must reach the client.
- `TestPrimaryNon2xxSkipsComparison` — 502 with JSON error body is relayed
  verbatim, and zero comparison activity is recorded.
- `TestCandidateDownDoesNotAffectPrimary` — candidate connection refused →
  client still gets fast 200, counted as error not mismatch.
- `TestMatchingOutputsCounted` — candidate wraps the same JSON in a fence →
  still a match; exercises extraction on the shadow path end to end.
- `TestPrimaryDownReturns502` — upstream failure surfaces as 502, no shadow
  fired.
- `TestSanitizeRequestID` — 6 cases around the trust boundary.

**Shutdown regression (`cmd/proxy/main_test.go`)** — SIGTERM while a
handler is mid-primary-call: asserts the client still gets its full
response AND that when `run` returns, the shadow's mismatch is already
counted. This is the exact race the review caught; it's now locked in.

Everything runs under `-race` in CI — with atomic counters, a WaitGroup,
and goroutine-per-shadow, the race detector is doing real work here.

---

## Part 6 — The review iteration (3 min)

An external review raised six points. One was a genuine bug (shutdown race
— reproduced, fixed, regression-tested). Three were fair production gaps
(unbounded shadow concurrency → semaphore with drop; untuned transport →
fixed; no header forwarding + non-2xx comparison pollution → both fixed).
One was reframed as a stated decision (no client timeout). One was
overstated (log "injection" — verified slog escapes newlines; downgraded to
ID hygiene and fixed that). Being able to say "we took review feedback,
triaged it honestly, and fixed what was real" is a strong signal.

---

## Anticipated Q&A

- **"Why not fire primary and shadow in parallel?"** Client waits only for
  the primary regardless; parallel adds failure-mode complexity for zero
  client-visible gain.
- **"What breaks first at 10x traffic?"** Pending connections to the
  candidate — that's what the semaphore caps; drops are counted so you'd
  see it in `/metrics`. Next step would be sampling (shadow 1% of traffic).
- **"Why drop shadows instead of queue?"** A delayed shadow has little
  value, and a queue converts candidate slowness into unbounded
  memory/connection growth.
- **"Race safety?"** `atomic.Int64` counters, WaitGroup for lifecycle,
  cloned headers into the goroutine, everything verified with `-race` in
  CI.
- **"Why not `httputil.ReverseProxy`?"** We need the primary's body in
  memory anyway for comparison, the response is small, and explicit code
  makes the sync/shadow split obvious to a reader.
- **"If you had more time?"** Sampling rate, Prometheus-format metrics,
  per-field diffs (which keys diverged, not just payloads), trace-ID
  propagation via OpenTelemetry.

---

## Delivery notes

- Open with the live demo (90 seconds): `time curl` showing ~76ms against a
  2s candidate, then the mismatch log line, then `/metrics`. It makes every
  later claim concrete.
- Keep the shutdown-race story for when they ask about hardening — "a
  reviewer found a race; let me show you the exact interleaving" is the
  strongest answer of the session.
- Demo script (three terminals or backgrounded):

  ```sh
  go run ./cmd/mockllm -addr :9001 -name primary   -delay 50ms -payload '{"answer": 1}'
  go run ./cmd/mockllm -addr :9002 -name candidate -delay 2s   -payload '```json
  {"answer": 2}
  ```'
  go run ./cmd/proxy

  time curl -X POST localhost:8080/v1/chat/completions \
    -H 'Content-Type: application/json' -d '{"prompt":"hello"}'
  # → {"answer": 1} in ~60ms; proxy log then shows the mismatch WARN
  curl localhost:8080/metrics
  ```
