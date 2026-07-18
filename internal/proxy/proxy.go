// Package proxy implements the shadow-traffic HTTP proxy: it serves client
// traffic synchronously from a primary upstream while firing a decoupled
// shadow request at a candidate upstream and logging mismatched outputs.
package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"shadowproxy/internal/compare"
	"shadowproxy/internal/extract"
	"shadowproxy/internal/metrics"
)

const maxBodyBytes = 4 << 20 // 4 MiB, generous for LLM payloads

// hopByHopHeaders must not be forwarded by a proxy (RFC 9110 §7.6.1).
var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

// Config holds the upstream endpoints and shadow behaviour.
type Config struct {
	PrimaryURL   string
	CandidateURL string
	// ShadowTimeout bounds the background candidate call. It also bounds
	// how long shutdown can take to drain in-flight shadows.
	ShadowTimeout time.Duration
	// MaxShadows caps concurrent in-flight shadow calls. Excess shadows
	// are dropped (counted in metrics) rather than queued: shadow traffic
	// is best-effort and must never backpressure the client path.
	MaxShadows int
}

// Server is the proxy HTTP handler for POST /v1/chat/completions.
type Server struct {
	cfg     Config
	client  *http.Client
	metrics *metrics.Counters
	logger  *slog.Logger
	sem     chan struct{} // shadow concurrency cap
	wg      sync.WaitGroup
}

// NewServer builds a Server. metrics and logger must be non-nil.
func NewServer(cfg Config, m *metrics.Counters, logger *slog.Logger) *Server {
	if cfg.ShadowTimeout <= 0 {
		cfg.ShadowTimeout = 10 * time.Second
	}
	if cfg.MaxShadows <= 0 {
		cfg.MaxShadows = 100
	}
	return &Server{
		cfg: cfg,
		client: &http.Client{Transport: &http.Transport{
			// Tuned for funnelling all traffic to two upstreams: the
			// default MaxIdleConnsPerHost (2) would churn connections
			// under concurrent load.
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 100,
			IdleConnTimeout:     90 * time.Second,
			// Deliberately no Client.Timeout: the primary call is bounded
			// by the caller's request context (the client decides how
			// long to wait), the shadow call by ShadowTimeout.
		}},
		metrics: m,
		logger:  logger,
		sem:     make(chan struct{}, cfg.MaxShadows),
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	reqID := sanitizeRequestID(r.Header.Get("X-Request-ID"))

	// Synchronous primary call on the caller's context: client-visible
	// latency is exactly the primary's latency.
	primary, err := s.call(r.Context(), s.cfg.PrimaryURL, body, r.Header)
	if err != nil {
		s.logger.Error("primary upstream failed", "request_id", reqID, "error", err)
		http.Error(w, "primary upstream error", http.StatusBadGateway)
		return
	}

	// Fire the shadow before writing the response; launching a goroutine
	// costs microseconds, so candidate latency never reaches the client.
	// Only successful primary responses are worth comparing: an upstream
	// error body (often JSON) versus a model answer is noise, not a
	// model mismatch. The header clone keeps the shadow independent of
	// the request's lifetime.
	if primary.status >= 200 && primary.status < 300 {
		s.launchShadow(r.Context(), reqID, body, r.Header.Clone(), primary)
	}

	copyHeaders(w.Header(), primary.header)
	w.WriteHeader(primary.status)
	_, _ = w.Write(primary.body)
}

// launchShadow starts a shadow goroutine within the concurrency cap. When
// the cap is reached the shadow is dropped instead of queued — a delayed
// shadow is of little value, and queuing would let candidate slowness
// accumulate unbounded work.
func (s *Server) launchShadow(reqCtx context.Context, reqID string, reqBody []byte, reqHeader http.Header, primary *upstreamResponse) {
	select {
	case s.sem <- struct{}{}:
	default:
		s.metrics.IncDropped()
		s.logger.Warn("shadow dropped: concurrency cap reached", "request_id", reqID)
		return
	}
	s.wg.Add(1)
	go s.runShadow(reqCtx, reqID, reqBody, reqHeader, primary)
}

// runShadow executes the asynchronous candidate call and compares outputs.
// reqCtx is the (possibly already cancelled) request context; the shadow
// re-roots it so client-side cancellation cannot kill the comparison.
func (s *Server) runShadow(reqCtx context.Context, reqID string, reqBody []byte, reqHeader http.Header, primary *upstreamResponse) {
	defer s.wg.Done()
	defer func() { <-s.sem }()

	// Decouple: WithoutCancel keeps context values (trace IDs) but drops
	// the caller's cancellation, and WithTimeout gives the shadow its own
	// independent deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), s.cfg.ShadowTimeout)
	defer cancel()

	candidate, err := s.call(ctx, s.cfg.CandidateURL, reqBody, reqHeader)
	if err != nil {
		s.metrics.IncError()
		s.logger.Warn("shadow candidate call failed", "request_id", reqID, "error", err)
		return
	}

	primaryJSON, err := extract.JSON(string(primary.body))
	if err != nil {
		s.metrics.IncError()
		s.logger.Warn("shadow: no JSON in primary output", "request_id", reqID, "error", err)
		return
	}
	candidateJSON, err := extract.JSON(string(candidate.body))
	if err != nil {
		s.metrics.IncError()
		s.logger.Warn("shadow: no JSON in candidate output", "request_id", reqID, "error", err)
		return
	}

	if compare.Equal(primaryJSON, candidateJSON) {
		s.metrics.IncMatch()
		s.logger.Info("shadow outputs match", "request_id", reqID)
		return
	}
	s.metrics.IncMismatch()
	s.logger.Warn("shadow mismatch",
		"request_id", reqID,
		"primary", string(primaryJSON),
		"candidate", string(candidateJSON),
	)
}

// Wait blocks until all in-flight shadows have finished. Bounded by
// ShadowTimeout, so it always terminates.
func (s *Server) Wait() { s.wg.Wait() }

type upstreamResponse struct {
	status int
	header http.Header
	body   []byte
}

// call POSTs body to url, forwarding the client's headers, and returns the
// full upstream response.
func (s *Server) call(ctx context.Context, url string, body []byte, header http.Header) (*upstreamResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	copyHeaders(req.Header, header)
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	return &upstreamResponse{status: resp.StatusCode, header: resp.Header, body: respBody}, nil
}

// copyHeaders copies end-to-end headers from src to dst, skipping
// hop-by-hop headers and Content-Length (net/http manages both).
func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		ck := http.CanonicalHeaderKey(k)
		if hopByHopHeaders[ck] || ck == "Content-Length" {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// sanitizeRequestID keeps a client-supplied X-Request-ID only if it is
// short and made of safe characters; otherwise a fresh ID is generated.
// This bounds log volume and prevents spoofed or junk IDs in the logs.
func sanitizeRequestID(id string) string {
	ok := len(id) > 0 && len(id) <= 64
	for _, r := range id {
		if !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' ||
			r == '-' || r == '_' || r == '.') {
			ok = false
			break
		}
	}
	if !ok {
		return newRequestID()
	}
	return id
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
