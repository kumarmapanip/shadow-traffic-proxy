# Live Demo Runbook — shadowproxy

~3 minutes, five beats. Each beat lists the command, the expected output,
and what to say. Prep everything before the session; restart the proxy
right before presenting so `/metrics` starts at zero and the log is clean.

Fallback if anything goes wrong live: `go test ./... -race -v` proves the
same claims with no ports or timing involved.

---

## Setup (before presenting)

```sh
cd /workspaces
go build -o bin/proxy ./cmd/proxy && go build -o bin/mockllm ./cmd/mockllm
```

Four terminals (or background jobs in one):

```sh
# T1 — fast primary
./bin/mockllm -addr :9001 -name primary -delay 50ms -payload '{"answer": 1}'

# T2 — slow, divergent candidate, output wrapped in a markdown fence
./bin/mockllm -addr :9002 -name candidate -delay 2s -payload '```json
{"answer": 2}
```'

# T3 — the proxy; keep this log visible, the mismatch appears here
./bin/proxy

# T4 — free terminal for the curls below
```

---

## Beat 1 — Synchronous primary, latency isolation (~30s)

```sh
time curl -X POST localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' -d '{"prompt":"hello"}'
```

Expected: `{"answer": 1}` in **~60ms**, against a **2s** candidate.

> Say: "The client's latency is the primary's latency plus one goroutine
> spawn. The candidate does not exist as far as the client is concerned."

## Beat 2 — Shadow execution + mismatch logging (~30s)

Wait ~2s after the curl, then show the proxy terminal:

```
level=WARN msg="shadow mismatch" request_id=... primary="{\"answer\":1}" candidate="{\"answer\":2}"
```

> Say: "Curl exited at 60 milliseconds — the connection was already closed.
> The shadow still completed: it extracted the JSON out of the candidate's
> markdown fence, compared semantically, and logged both payloads under one
> request ID."

(That one sentence covers decoupling, extraction, comparison, and logging.)

## Beat 3 — Metrics (~15s)

```sh
curl localhost:8080/metrics
```

Expected:

```json
{"total":1,"matches":0,"mismatches":1,"errors":0,"dropped":0,"match_rate_pct":0}
```

Optional: fire a few more curls, watch the counters move in real time.

## Beat 4 — Graceful drain on SIGTERM (optional, ~30s)

```sh
curl -X POST localhost:8080/v1/chat/completions -d '{}' & sleep 0.3; pkill -TERM -x proxy
```

Expected: proxy log shows `shutdown requested`, then ~2s later the shadow
result, and only then `shutdown complete`.

> Say: "SIGTERM doesn't lose in-flight work — in-flight handlers drain
> first, then their shadows, before the process exits."

Restart `./bin/proxy` if you want to continue with Beat 5.

## Beat 5 — Candidate failure is not client failure (optional, ~20s)

Kill the candidate (Ctrl-C in T2, or `pkill -f "addr :9002"`), then:

```sh
curl -X POST localhost:8080/v1/chat/completions -d '{}'   # still a fast 200
curl localhost:8080/metrics                               # errors: 1, rate unchanged
```

> Say: "A dead candidate is an error line in the logs, not an incident for
> the client — and it's counted separately from mismatches, so the match
> rate stays honest."

---

## Closer — the same story, automated (~30s)

```sh
go test ./... -race -count=1 -v
```

Point at the test names as they scroll:

- `TestPrimaryLatencyUnaffectedBySlowCandidate` — Beat 1, as code
- `TestShadowSurvivesCancelledRequestContext` — Beat 2's decoupling, deterministically
- `TestRunDrainsHandlersThenShadows` — Beat 4, the shutdown race regression
- `TestCandidateDownDoesNotAffectPrimary` — Beat 5

> Say: "Everything you just saw by hand runs in CI on every push, under the
> race detector."

---

## Cleanup

```sh
pkill -x proxy; pkill -x mockllm
```

## Quick reference — what each beat proves

| Beat | Requirement |
|---|---|
| 1 | Synchronous primary; candidate latency isolated |
| 2 | Async shadow surviving connection close; JSON extraction; mismatch logging |
| 3 | `/metrics` extension — realtime match rate |
| 4 | Context/lifecycle management; drain-on-shutdown |
| 5 | Failure isolation; three-way outcome semantics |
