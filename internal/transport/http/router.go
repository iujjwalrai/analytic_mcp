// Package httptransport wires the HTTP surface: health checks, the management API and the MCP endpoint.
package httptransport

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// maxMCPBodyBytes caps one MCP request body. Queries are limited to 100,000 characters,
// so this leaves room for parameters and JSON-RPC framing.
const maxMCPBodyBytes = 1 << 20

// Options are the optional parts of the router. Nil fields are not mounted.
type Options struct {
	// Ready reports whether the server can serve traffic (platform DB reachable).
	Ready func(ctx context.Context) error
	// API serves the management API under /api/v1.
	API *API
	// MCP serves the MCP endpoint at /mcp. It does its own authentication.
	MCP http.Handler
}

// NewRouter builds the root HTTP handler.
func NewRouter(logger *slog.Logger, opts Options) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(requestLogger(logger))
	r.Use(middleware.Recoverer)

	// Liveness: the process is up. Never touches dependencies.
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	if opts.Ready != nil {
		// Readiness: dependencies are reachable. Fails with 503 when the platform DB is down.
		r.Get("/readyz", func(w http.ResponseWriter, req *http.Request) {
			ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
			defer cancel()
			if err := opts.Ready(ctx); err != nil {
				logger.Warn("readiness check failed", slog.String("detail", err.Error()))
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
		})
	}

	if opts.API != nil {
		r.Route("/api/v1", opts.API.routes)
	}

	if opts.MCP != nil {
		r.Handle("/mcp", http.MaxBytesHandler(opts.MCP, maxMCPBodyBytes))
	}

	return r
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client may have gone away; nothing useful to do with the error
}

// requestLogger logs one structured line per request. It never logs headers or bodies,
// so credentials in Authorization headers cannot leak into logs.
func requestLogger(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)
			logger.LogAttrs(r.Context(), slog.LevelInfo, "http request",
				slog.String("request_id", middleware.GetReqID(r.Context())),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", ww.Status()),
				slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			)
		})
	}
}
