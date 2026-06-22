package metrics

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewOpsHandler returns an http.Handler exposing /metrics for the given
// registry, served from a dedicated mux. It is mounted on the SEPARATE ops
// listener (LETHE_METRICS_ADDR) only — never on the git proxy or the API
// listener — so scrape traffic stays off the data-plane and never passes
// through the auth-wrapped handler.
func NewOpsHandler(reg *prometheus.Registry) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	return mux
}

// StartOpsServer binds an http.Server for the ops handler on addr in a
// background goroutine and returns a shutdown closure. A bind/serve error after
// startup is reported via onError (nil tolerated) so an ops-listener failure
// never takes down the data-plane. The returned closure gracefully shuts the
// server down with a short timeout; it is safe to call once.
//
// Caller contract: only call this when addr is non-empty. With LETHE_METRICS_ADDR
// unset the caller skips this entirely and NO listener is bound — default
// behaviour unchanged.
func StartOpsServer(ctx context.Context, addr string, reg *prometheus.Registry, onError func(error)) func() {
	srv := &http.Server{
		Addr:              addr,
		Handler:           NewOpsHandler(reg),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			if onError != nil {
				onError(err)
			}
		}
	}()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	return func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}
}
