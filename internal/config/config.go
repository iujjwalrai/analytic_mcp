// Package config loads and validates analytic_mcp settings from AMCP_* environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Config holds process-wide settings. It is built once at startup and passed explicitly.
type Config struct {
	// HTTPAddr is the listen address for the HTTP server (management API, /mcp, /healthz).
	HTTPAddr string
	// LogLevel is the minimum slog level that is emitted.
	LogLevel slog.Level
	// ShutdownTimeout bounds how long graceful shutdown waits for in-flight requests.
	ShutdownTimeout time.Duration
}

const (
	defaultHTTPAddr        = ":8080"
	defaultLogLevel        = "info"
	defaultShutdownTimeout = 10 * time.Second
)

// Load reads configuration using getenv (normally os.Getenv) and validates it.
// All validation problems are returned together.
func Load(getenv func(string) string) (Config, error) {
	var errs []error

	cfg := Config{
		HTTPAddr:        valueOr(getenv("AMCP_HTTP_ADDR"), defaultHTTPAddr),
		ShutdownTimeout: defaultShutdownTimeout,
	}

	if err := cfg.LogLevel.UnmarshalText([]byte(valueOr(getenv("AMCP_LOG_LEVEL"), defaultLogLevel))); err != nil {
		errs = append(errs, fmt.Errorf("AMCP_LOG_LEVEL: must be one of debug, info, warn, error"))
	}

	if raw := getenv("AMCP_SHUTDOWN_TIMEOUT"); raw != "" {
		d, err := time.ParseDuration(raw)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("AMCP_SHUTDOWN_TIMEOUT: invalid duration %q", raw))
		case d <= 0:
			errs = append(errs, errors.New("AMCP_SHUTDOWN_TIMEOUT: must be positive"))
		default:
			cfg.ShutdownTimeout = d
		}
	}

	if err := errors.Join(errs...); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

func valueOr(v, def string) string {
	if v = strings.TrimSpace(v); v == "" {
		return def
	}
	return v
}
