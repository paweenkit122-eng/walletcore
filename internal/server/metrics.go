// Package server — HTTP metrics instrumentation for Prometheus.
//
// WHERE THIS GOES:
//   Copy this file into your WalletCore repo at: internal/server/metrics.go
//   (same package as server.go, so it can see the router).
//
// WHAT IT DOES:
//   - Exposes two metrics that Prometheus will scrape at GET /metrics:
//       http_requests_total           (counter)   — how many requests, by status
//       http_request_duration_seconds (histogram) — latency, so we can ask for p95/p99
//   - A middleware wraps every request to measure how long it took and what
//     status code came back, labeled by the chi *route pattern* (e.g.
//     "/api/v1/transfers") NOT the raw path, so we don't explode cardinality.
package server

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// Counter: total requests, split by method, route and HTTP status.
	httpRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Total HTTP requests, labeled by method, route and status code.",
		},
		[]string{"method", "route", "status"},
	)

	// Histogram: request latency in seconds. Buckets are the Prometheus
	// defaults (5ms .. 10s), which is plenty to compute p95/p99 later.
	httpRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "HTTP request latency in seconds, labeled by method and route.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "route"},
	)
)

// metricsMiddleware records count + latency for every request.
//
// It records inside a deferred func so the numbers are still captured even if
// a handler panics (the Recoverer middleware turns that into a 500, which we
// then see on the wrapped writer).
func metricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// Wrap the writer so we can read back the status code afterwards.
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

		defer func() {
			// The matched route pattern is only known *after* routing has run.
			route := chi.RouteContext(r.Context()).RoutePattern()
			if route == "" {
				route = "unknown" // e.g. 404s that matched no route
			}

			status := ww.Status()
			if status == 0 {
				status = http.StatusOK // no explicit WriteHeader == implicit 200
			}

			httpRequestsTotal.
				WithLabelValues(r.Method, route, strconv.Itoa(status)).
				Inc()
			httpRequestDuration.
				WithLabelValues(r.Method, route).
				Observe(time.Since(start).Seconds())
		}()

		next.ServeHTTP(ww, r)
	})
}
