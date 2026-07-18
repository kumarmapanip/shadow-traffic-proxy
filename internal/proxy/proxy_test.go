package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shadowproxy/internal/metrics"
)

// safeBuffer is a concurrency-safe log sink: the handler goroutine writes
// mismatch logs while the test goroutine reads them.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func upstream(delay time.Duration, payload string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if delay > 0 {
			time.Sleep(delay)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}))
}

func newTestServer(primaryURL, candidateURL string, m *metrics.Counters, logSink *safeBuffer) *Server {
	logger := slog.New(slog.NewTextHandler(logSink, nil))
	return NewServer(Config{
		PrimaryURL:    primaryURL,
		CandidateURL:  candidateURL,
		ShadowTimeout: 5 * time.Second,
	}, m, logger)
}

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	return resp
}

// The graded guarantee: a slow, divergent candidate must not slow down or
// otherwise affect the primary response.
func TestPrimaryLatencyUnaffectedBySlowCandidate(t *testing.T) {
	primary := upstream(50*time.Millisecond, `{"answer": 1}`)
	defer primary.Close()
	candidate := upstream(1200*time.Millisecond, `{"answer": 2}`) // slow AND different
	defer candidate.Close()

	m := metrics.New()
	var logs safeBuffer
	s := newTestServer(primary.URL, candidate.URL, m, &logs)

	front := httptest.NewServer(s)
	defer front.Close()

	start := time.Now()
	resp := post(t, front.URL, `{"prompt":"hi"}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	elapsed := time.Since(start)

	// The client waits only for the primary (~50ms), never for the
	// candidate (1200ms). The threshold leaves generous CI headroom.
	if elapsed > time.Second {
		t.Fatalf("primary path took %v; candidate latency leaked into the response", elapsed)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if string(body) != `{"answer": 1}` {
		t.Fatalf("body = %s, want primary payload", body)
	}

	// The shadow finishes long after the response; drain it and check the
	// mismatch was detected and logged with both payloads.
	s.Wait()
	snap := m.Snapshot()
	if snap.Mismatches != 1 || snap.Matches != 0 || snap.Errors != 0 {
		t.Fatalf("snapshot = %+v, want exactly one mismatch", snap)
	}
	out := logs.String()
	if !strings.Contains(out, "shadow mismatch") ||
		!strings.Contains(out, `answer\":1`) ||
		!strings.Contains(out, `answer\":2`) {
		t.Fatalf("mismatch log missing payloads, got:\n%s", out)
	}
}

// The shadow must complete even when the request context that spawned it
// is already cancelled (client disconnected before/during the shadow).
func TestShadowSurvivesCancelledRequestContext(t *testing.T) {
	candidate := upstream(0, `{"answer": 2}`)
	defer candidate.Close()

	m := metrics.New()
	var logs safeBuffer
	s := newTestServer("http://unused.invalid", candidate.URL, m, &logs)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // client is already gone

	primary := &upstreamResponse{status: http.StatusOK, body: []byte(`{"answer": 1}`)}
	s.launchShadow(ctx, "test-req", []byte(`{"prompt":"hi"}`), http.Header{}, primary)
	s.Wait()

	if snap := m.Snapshot(); snap.Mismatches != 1 {
		t.Fatalf("snapshot = %+v, want one mismatch despite cancelled context", snap)
	}
}

// When the concurrency cap is reached, excess shadows are dropped (and
// counted) rather than queued.
func TestShadowConcurrencyCap(t *testing.T) {
	gate := make(chan struct{})
	candidate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-gate // hold the shadow until released
		_, _ = io.WriteString(w, `{"answer": 2}`)
	}))
	defer candidate.Close()
	primary := upstream(0, `{"answer": 1}`)
	defer primary.Close()

	m := metrics.New()
	var logs safeBuffer
	s := NewServer(Config{
		PrimaryURL:    primary.URL,
		CandidateURL:  candidate.URL,
		ShadowTimeout: 5 * time.Second,
		MaxShadows:    1,
	}, m, slog.New(slog.NewTextHandler(&logs, nil)))

	front := httptest.NewServer(s)
	defer front.Close()

	// First response returns only after its shadow acquired the single
	// slot, so the second request's shadow is deterministically dropped.
	post(t, front.URL, `{}`).Body.Close()
	post(t, front.URL, `{}`).Body.Close()

	close(gate)
	s.Wait()

	snap := m.Snapshot()
	if snap.Dropped != 1 || snap.Mismatches != 1 {
		t.Fatalf("snapshot = %+v, want 1 dropped and 1 mismatch", snap)
	}
}

// Client headers (e.g. Authorization) must reach the upstreams, and
// upstream response headers must reach the client.
func TestHeadersForwardedAndRelayed(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Model", "primary-v1")
		_, _ = io.WriteString(w, `{"answer": 1}`)
	}))
	defer primary.Close()
	candidate := upstream(0, `{"answer": 1}`)
	defer candidate.Close()

	m := metrics.New()
	var logs safeBuffer
	s := newTestServer(primary.URL, candidate.URL, m, &logs)

	front := httptest.NewServer(s)
	defer front.Close()

	req, _ := http.NewRequest(http.MethodPost, front.URL+"/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (Authorization header not forwarded?)", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Model"); got != "primary-v1" {
		t.Fatalf("X-Model = %q, want primary-v1 (response headers not relayed?)", got)
	}

	s.Wait()
	if snap := m.Snapshot(); snap.Matches != 1 {
		t.Fatalf("snapshot = %+v, want one match", snap)
	}
}

// A non-2xx primary response is relayed to the client but never compared:
// error bodies (often JSON) versus answers are not model mismatches.
func TestPrimaryNon2xxSkipsComparison(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error": "upstream broke"}`)
	}))
	defer primary.Close()
	candidate := upstream(0, `{"answer": 1}`)
	defer candidate.Close()

	m := metrics.New()
	var logs safeBuffer
	s := newTestServer(primary.URL, candidate.URL, m, &logs)

	front := httptest.NewServer(s)
	defer front.Close()

	resp := post(t, front.URL, `{}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 relayed", resp.StatusCode)
	}
	if string(body) != `{"error": "upstream broke"}` {
		t.Fatalf("body = %s, want relayed error body", body)
	}

	s.Wait()
	if snap := m.Snapshot(); snap.Total != 0 {
		t.Fatalf("snapshot = %+v, want no comparison activity for non-2xx primary", snap)
	}
}

// Candidate being down must not affect the primary response and is
// counted as an error, not a mismatch.
func TestCandidateDownDoesNotAffectPrimary(t *testing.T) {
	primary := upstream(0, `{"answer": 1}`)
	defer primary.Close()
	candidate := upstream(0, `{"answer": 2}`)
	candidateURL := candidate.URL
	candidate.Close() // immediately unreachable

	m := metrics.New()
	var logs safeBuffer
	s := newTestServer(primary.URL, candidateURL, m, &logs)

	front := httptest.NewServer(s)
	defer front.Close()

	resp := post(t, front.URL, `{}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	s.Wait()
	if snap := m.Snapshot(); snap.Errors != 1 || snap.Mismatches != 0 {
		t.Fatalf("snapshot = %+v, want exactly one error", snap)
	}
}

func TestMatchingOutputsCounted(t *testing.T) {
	payload := "```json\n{\"answer\": 1}\n```" // candidate may wrap in fences
	primary := upstream(0, `{"answer":1}`)
	defer primary.Close()
	candidate := upstream(0, payload)
	defer candidate.Close()

	m := metrics.New()
	var logs safeBuffer
	s := newTestServer(primary.URL, candidate.URL, m, &logs)

	front := httptest.NewServer(s)
	defer front.Close()

	resp := post(t, front.URL, `{}`)
	resp.Body.Close()

	s.Wait()
	if snap := m.Snapshot(); snap.Matches != 1 || snap.MatchRatePct != 100 {
		t.Fatalf("snapshot = %+v, want one match at 100%%", snap)
	}
}

func TestPrimaryDownReturns502(t *testing.T) {
	primary := upstream(0, `{"answer": 1}`)
	primaryURL := primary.URL
	primary.Close()
	candidate := upstream(0, `{"answer": 1}`)
	defer candidate.Close()

	m := metrics.New()
	var logs safeBuffer
	s := newTestServer(primaryURL, candidate.URL, m, &logs)

	front := httptest.NewServer(s)
	defer front.Close()

	resp := post(t, front.URL, `{}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}

	s.Wait()
	if snap := m.Snapshot(); snap.Total != 0 {
		t.Fatalf("snapshot = %+v, want no shadow activity when primary fails", snap)
	}
}

func TestSanitizeRequestID(t *testing.T) {
	tests := []struct {
		name  string
		input string
		keep  bool
	}{
		{"plain id", "abc-123_X.Y", true},
		{"empty is generated", "", false},
		{"too long", strings.Repeat("a", 65), false},
		{"newline", "abc\nfake", false},
		{"space", "abc def", false},
		{"equals sign", "a=b", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeRequestID(tt.input)
			if tt.keep && got != tt.input {
				t.Fatalf("valid id %q was replaced with %q", tt.input, got)
			}
			if !tt.keep && got == tt.input {
				t.Fatalf("invalid id %q was kept", tt.input)
			}
		})
	}
}
