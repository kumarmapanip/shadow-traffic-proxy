// Command proxy runs the shadow-traffic proxy.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"shadowproxy/internal/metrics"
	"shadowproxy/internal/proxy"
)

func main() {
	addr := env("LISTEN_ADDR", ":8080")
	primaryURL := env("PRIMARY_URL", "http://localhost:9001/v1/chat/completions")
	candidateURL := env("CANDIDATE_URL", "http://localhost:9002/v1/chat/completions")
	shadowTimeout := envDuration("SHADOW_TIMEOUT", 10*time.Second)
	maxShadows := envInt("MAX_SHADOWS", 100)

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	m := metrics.New()
	s := proxy.NewServer(proxy.Config{
		PrimaryURL:    primaryURL,
		CandidateURL:  candidateURL,
		ShadowTimeout: shadowTimeout,
		MaxShadows:    maxShadows,
	}, m, logger)

	mux := http.NewServeMux()
	mux.Handle("POST /v1/chat/completions", s)
	mux.Handle("GET /metrics", m)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Error("listen failed", "addr", addr, "error", err)
		os.Exit(1)
	}
	httpSrv := &http.Server{Handler: mux}

	stop := make(chan struct{})
	go func() {
		sigCtx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		<-sigCtx.Done()
		logger.Info("shutdown requested")
		close(stop)
	}()

	logger.Info("proxy listening",
		"addr", addr,
		"primary", primaryURL,
		"candidate", candidateURL,
		"shadow_timeout", shadowTimeout,
		"max_shadows", maxShadows,
	)
	if err := run(ln, httpSrv, s, stop, logger); err != nil {
		logger.Error("server failed", "error", err)
		os.Exit(1)
	}
	logger.Info("shutdown complete")
}

// run serves until stop is closed, then drains in strict order: first
// in-flight handlers (via Shutdown), then in-flight shadows (via s.Wait).
// The order matters — a handler may launch a shadow at any point until it
// returns, so waiting on shadows before handlers have finished could miss
// a shadow that has not been launched yet.
func run(ln net.Listener, httpSrv *http.Server, s *proxy.Server, stop <-chan struct{}, logger *slog.Logger) error {
	shutdownDone := make(chan error, 1)
	go func() {
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutdownDone <- httpSrv.Shutdown(ctx)
	}()

	err := httpSrv.Serve(ln)
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if err := <-shutdownDone; err != nil {
		// Handlers did not finish within the shutdown deadline; their
		// connections were force-closed and shadows may be incomplete.
		logger.Error("graceful shutdown incomplete", "error", err)
	}
	s.Wait()
	return nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
