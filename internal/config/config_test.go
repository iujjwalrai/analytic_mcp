package config

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

const testDSN = "postgres://amcp:secret-password@localhost:5432/amcp_platform"

var testKey = base64.StdEncoding.EncodeToString(make([]byte, 32))

// envFrom returns a getenv that has the required variables set, overridden by m.
func envFrom(m map[string]string) func(string) string {
	env := map[string]string{
		"AMCP_PLATFORM_DSN":   testDSN,
		"AMCP_ENCRYPTION_KEY": testKey,
	}
	for k, v := range m {
		env[k] = v
	}
	return func(k string) string { return env[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(envFrom(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", cfg.HTTPAddr)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want info", cfg.LogLevel)
	}
	if cfg.ShutdownTimeout != 10*time.Second {
		t.Errorf("ShutdownTimeout = %v, want 10s", cfg.ShutdownTimeout)
	}
	if cfg.Pool != DefaultPoolSettings() {
		t.Errorf("Pool = %+v, want defaults %+v", cfg.Pool, DefaultPoolSettings())
	}
	if cfg.Network.AllowLoopback || cfg.Network.AllowPrivateNetworks {
		t.Errorf("Network = %+v, want everything blocked by default", cfg.Network)
	}
	if cfg.Query != DefaultQueryLimits() || cfg.Query.MaxBytes != 2097152 || cfg.Query.MaxCost != 1_000_000 {
		t.Errorf("Query = %+v, want defaults with 2 MiB and a cost limit of 1000000", cfg.Query)
	}
	if cfg.RateLimit != (RateLimit{PerMinute: 120, Burst: 20}) {
		t.Errorf("RateLimit = %+v, want 120/min burst 20", cfg.RateLimit)
	}
	if cfg.SchemaCacheTTL != 5*time.Minute {
		t.Errorf("SchemaCacheTTL = %v, want 5m", cfg.SchemaCacheTTL)
	}
	if len(cfg.EncryptionKey) != 32 {
		t.Errorf("EncryptionKey length = %d, want 32", len(cfg.EncryptionKey))
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(envFrom(map[string]string{
		"AMCP_HTTP_ADDR":              "127.0.0.1:9000",
		"AMCP_LOG_LEVEL":              "debug",
		"AMCP_SHUTDOWN_TIMEOUT":       "3s",
		"AMCP_ALLOW_PRIVATE_NETWORKS": "true",
		"AMCP_ALLOW_LOOPBACK":         "1",
		"AMCP_POOL_MAX_OPEN_CONNS":    "10",
		"AMCP_POOL_MAX_IDLE_CONNS":    "4",
		"AMCP_POOL_CONN_LIFETIME":     "5m",
		"AMCP_CONNECT_TIMEOUT":        "2s",
		"AMCP_SCHEMA_CACHE_TTL":       "30s",
		"AMCP_QUERY_TIMEOUT":          "2s",
		"AMCP_QUERY_MAX_ROWS":         "10",
		"AMCP_QUERY_MAX_BYTES":        "4096",
		"AMCP_QUERY_MAX_CONCURRENT":   "1",
		"AMCP_QUERY_MAX_COST":         "0",
		"AMCP_RATE_LIMIT_PER_MINUTE":  "60",
		"AMCP_RATE_LIMIT_BURST":       "5",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.HTTPAddr != "127.0.0.1:9000" || cfg.LogLevel != slog.LevelDebug || cfg.ShutdownTimeout != 3*time.Second {
		t.Errorf("unexpected config: %v", cfg)
	}
	if !cfg.Network.AllowPrivateNetworks || !cfg.Network.AllowLoopback {
		t.Errorf("Network = %+v, want both allowed", cfg.Network)
	}
	if q := (QueryLimits{Timeout: 2 * time.Second, MaxRows: 10, MaxBytes: 4096, MaxConcurrent: 1, MaxCost: 0}); cfg.Query != q {
		t.Errorf("Query = %+v, want %+v", cfg.Query, q)
	}
	if cfg.RateLimit != (RateLimit{PerMinute: 60, Burst: 5}) {
		t.Errorf("RateLimit = %+v, want 60/min burst 5", cfg.RateLimit)
	}
	if cfg.SchemaCacheTTL != 30*time.Second {
		t.Errorf("SchemaCacheTTL = %v, want 30s", cfg.SchemaCacheTTL)
	}
	want := PoolSettings{MaxOpenConns: 10, MaxIdleConns: 4, ConnLifetime: 5 * time.Minute, ConnectTimeout: 2 * time.Second}
	if cfg.Pool != want {
		t.Errorf("Pool = %+v, want %+v", cfg.Pool, want)
	}
}

func TestLoadInvalidReportsEveryProblem(t *testing.T) {
	_, err := Load(func(k string) string {
		return map[string]string{
			"AMCP_LOG_LEVEL":              "loud",
			"AMCP_SHUTDOWN_TIMEOUT":       "-1s",
			"AMCP_ENCRYPTION_KEY":         "c2hvcnQ=", // "short"
			"AMCP_ALLOW_LOOPBACK":         "maybe",
			"AMCP_POOL_MAX_OPEN_CONNS":    "0",
			"AMCP_QUERY_MAX_ROWS":         "-5",
			"AMCP_QUERY_MAX_COST":         "-1",
			"AMCP_ALLOW_PRIVATE_NETWORKS": "yes please",
		}[k]
	})
	if err == nil {
		t.Fatal("Load() error = nil, want error")
	}
	for _, want := range []string{
		"AMCP_LOG_LEVEL", "AMCP_SHUTDOWN_TIMEOUT", "AMCP_PLATFORM_DSN: required",
		"AMCP_ENCRYPTION_KEY: must be 32 bytes", "AMCP_ALLOW_LOOPBACK", "AMCP_POOL_MAX_OPEN_CONNS",
		"AMCP_ALLOW_PRIVATE_NETWORKS", "AMCP_QUERY_MAX_ROWS", "AMCP_QUERY_MAX_COST",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestLoadRejectsIdleAboveOpen(t *testing.T) {
	_, err := Load(envFrom(map[string]string{"AMCP_POOL_MAX_OPEN_CONNS": "2", "AMCP_POOL_MAX_IDLE_CONNS": "3"}))
	if err == nil || !strings.Contains(err.Error(), "must not exceed") {
		t.Fatalf("Load() error = %v, want idle > open rejected", err)
	}
}

func TestLoadRejectsUnparseableDuration(t *testing.T) {
	_, err := Load(envFrom(map[string]string{"AMCP_SHUTDOWN_TIMEOUT": "soon"}))
	if err == nil || !strings.Contains(err.Error(), "invalid duration") {
		t.Fatalf("Load() error = %v, want invalid duration", err)
	}
}

func TestConfigNeverPrintsSecrets(t *testing.T) {
	cfg, err := Load(envFrom(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	for _, out := range []string{fmt.Sprint(cfg), fmt.Sprintf("%+v", cfg), cfg.LogValue().String()} {
		if strings.Contains(out, "secret-password") || strings.Contains(out, testKey) {
			t.Errorf("formatted config leaks a secret: %s", out)
		}
	}
}
