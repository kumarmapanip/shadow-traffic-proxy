package main

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shadowproxy/internal/metrics"
	"shadowproxy/internal/proxy"
)

// Regression test for the shutdown-ordering race: run must not return
// before in-flight handlers have finished AND the shadows they launched
// have drained. A handler launches its shadow just before it returns, so
// waiting on shadows before waiting on handlers misses the last shadows.
func TestRunDrainsHandlersThenShadows(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, `{"answer": 1}`)
	}))
	defer primary.Close()
	candidate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, `{"answer": 2}`)
	}))
	defer candidate.Close()

	m := metrics.New()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := proxy.NewServer(proxy.Config{
		PrimaryURL:    primary.URL,
		CandidateURL:  candidate.URL,
		ShadowTimeout: 5 * time.Second,
	}, m, logger)

	mux := http.NewServeMux()
	mux.Handle("POST /v1/chat/completions", s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	httpSrv := &http.Server{Handler: mux}
	stop := make(chan struct{})
	runErr := make(chan error, 1)
	go func() { runErr <- run(ln, httpSrv, s, stop, logger) }()

	type result struct {
		status int
		body   string
		err    error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, err := http.Post("http://"+ln.Addr().String()+"/v1/chat/completions",
			"application/json", strings.NewReader(`{}`))
		if err != nil {
			resCh <- result{err: err}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		resCh <- result{status: resp.StatusCode, body: string(b)}
	}()

	// Shutdown lands while the handler is still mid-primary-call (300ms).
	time.Sleep(100 * time.Millisecond)
	close(stop)

	// The in-flight request must still be answered, not cut.
	res := <-resCh
	if res.err != nil || res.status != http.StatusOK || res.body != `{"answer": 1}` {
		t.Fatalf("in-flight request was cut during shutdown: %+v", res)
	}

	// And run must not return before that handler's shadow has drained:
	// the mismatch is already counted when run returns.
	if err := <-runErr; err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if snap := m.Snapshot(); snap.Mismatches != 1 {
		t.Fatalf("run returned before the shadow drained: %+v", snap)
	}
}
