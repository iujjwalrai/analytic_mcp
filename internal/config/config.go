// Package config loads and validates analytic_mcp settings from AMCP_* environment variables.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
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

	// PlatformDSN points at the platform metadata database. Never logged.
	PlatformDSN string
	// EncryptionKey is the 32-byte AES-256 key used to seal customer database passwords. Never logged.
	EncryptionKey []byte

	// Network holds outbound destination rules for customer databases.
	Network NetworkPolicy
	// Pool holds connection pool settings for each customer database.
	Pool PoolSettings

	// SchemaCacheTTL is how long introspected schema metadata is reused before it is
	// reloaded (AMCP_SCHEMA_CACHE_TTL). A manual refresh drops it immediately.
	SchemaCacheTTL time.Duration

	// Query bounds every execute_sql call.
	Query QueryLimits

	// RateLimit bounds requests per API key (agent and admin), per replica.
	RateLimit RateLimit
}

// RateLimit is a token bucket per API key.
type RateLimit struct {
	PerMinute int // AMCP_RATE_LIMIT_PER_MINUTE: sustained requests per minute
	Burst     int // AMCP_RATE_LIMIT_BURST: requests allowed at once above the sustained rate
}

// QueryLimits bounds the work and output of one agent query. Enforced server-side.
type QueryLimits struct {
	Timeout       time.Duration // AMCP_QUERY_TIMEOUT
	MaxRows       int           // AMCP_QUERY_MAX_ROWS
	MaxBytes      int           // AMCP_QUERY_MAX_BYTES: JSON size of the returned rows
	MaxConcurrent int           // AMCP_QUERY_MAX_CONCURRENT: per connection, per replica
	MaxCost       int           // AMCP_QUERY_MAX_COST: planner cost estimate above which a query is refused; 0 turns the check off
}

// MaxMessageBytes caps any single message read from a customer database, such as one
// result row. A larger message is refused before it is read into memory, so one huge
// value cannot exhaust the server's memory. It is four times the default MaxBytes, so
// ordinary wide rows still fit.
const MaxMessageBytes = 8 << 20 // 8 MiB

// DefaultQueryLimits are the starting limits from the engineering spec.
func DefaultQueryLimits() QueryLimits {
	return QueryLimits{
		Timeout:       5 * time.Second,
		MaxRows:       1000,
		MaxBytes:      2 << 20, // 2 MiB
		MaxConcurrent: 5,
		MaxCost:       1_000_000,
	}
}

// NetworkPolicy relaxes the default outbound rules. Link-local and cloud metadata
// addresses are always blocked regardless of these flags.
type NetworkPolicy struct {
	AllowPrivateNetworks bool // AMCP_ALLOW_PRIVATE_NETWORKS: RFC 1918, CGNAT and IPv6 ULA ranges
	AllowLoopback        bool // AMCP_ALLOW_LOOPBACK: 127.0.0.0/8 and ::1
}

// PoolSettings bounds resource use per customer database connection.
type PoolSettings struct {
	MaxOpenConns   int           // AMCP_POOL_MAX_OPEN_CONNS
	MaxIdleConns   int           // AMCP_POOL_MAX_IDLE_CONNS
	ConnLifetime   time.Duration // AMCP_POOL_CONN_LIFETIME
	ConnectTimeout time.Duration // AMCP_CONNECT_TIMEOUT
}

// String hides secrets so a Config can never leak them through %v or slog.
func (c Config) String() string {
	return fmt.Sprintf("Config{HTTPAddr:%s LogLevel:%s ShutdownTimeout:%s PlatformDSN:[redacted] EncryptionKey:[redacted] Network:%+v Pool:%+v SchemaCacheTTL:%s Query:%+v RateLimit:%+v}",
		c.HTTPAddr, c.LogLevel, c.ShutdownTimeout, c.Network, c.Pool, c.SchemaCacheTTL, c.Query, c.RateLimit)
}

// LogValue implements slog.LogValuer with secrets redacted.
func (c Config) LogValue() slog.Value { return slog.StringValue(c.String()) }

// DefaultPoolSettings are the starting limits from the engineering spec.
func DefaultPoolSettings() PoolSettings {
	return PoolSettings{
		MaxOpenConns:   5,
		MaxIdleConns:   2,
		ConnLifetime:   30 * time.Minute,
		ConnectTimeout: 5 * time.Second,
	}
}

const (
	defaultHTTPAddr        = ":8080"
	defaultLogLevel        = "info"
	defaultShutdownTimeout = 10 * time.Second
	defaultSchemaCacheTTL  = 5 * time.Minute
)

// Load reads configuration using getenv (normally os.Getenv) and validates it.
// All validation problems are returned together.
func Load(getenv func(string) string) (Config, error) {
	p := parser{getenv: getenv}

	cfg := Config{
		HTTPAddr:        valueOr(getenv("AMCP_HTTP_ADDR"), defaultHTTPAddr),
		ShutdownTimeout: p.duration("AMCP_SHUTDOWN_TIMEOUT", defaultShutdownTimeout),
		PlatformDSN:     p.required("AMCP_PLATFORM_DSN"),
		EncryptionKey:   p.key32("AMCP_ENCRYPTION_KEY"),
		Network: NetworkPolicy{
			AllowPrivateNetworks: p.boolean("AMCP_ALLOW_PRIVATE_NETWORKS"),
			AllowLoopback:        p.boolean("AMCP_ALLOW_LOOPBACK"),
		},
		SchemaCacheTTL: p.duration("AMCP_SCHEMA_CACHE_TTL", defaultSchemaCacheTTL),
	}

	def := DefaultPoolSettings()
	cfg.Pool = PoolSettings{
		MaxOpenConns:   p.positiveInt("AMCP_POOL_MAX_OPEN_CONNS", def.MaxOpenConns),
		MaxIdleConns:   p.positiveInt("AMCP_POOL_MAX_IDLE_CONNS", def.MaxIdleConns),
		ConnLifetime:   p.duration("AMCP_POOL_CONN_LIFETIME", def.ConnLifetime),
		ConnectTimeout: p.duration("AMCP_CONNECT_TIMEOUT", def.ConnectTimeout),
	}
	defQ := DefaultQueryLimits()
	cfg.Query = QueryLimits{
		Timeout:       p.duration("AMCP_QUERY_TIMEOUT", defQ.Timeout),
		MaxRows:       p.positiveInt("AMCP_QUERY_MAX_ROWS", defQ.MaxRows),
		MaxBytes:      p.positiveInt("AMCP_QUERY_MAX_BYTES", defQ.MaxBytes),
		MaxConcurrent: p.positiveInt("AMCP_QUERY_MAX_CONCURRENT", defQ.MaxConcurrent),
		MaxCost:       p.nonNegativeInt("AMCP_QUERY_MAX_COST", defQ.MaxCost),
	}

	cfg.RateLimit = RateLimit{
		PerMinute: p.positiveInt("AMCP_RATE_LIMIT_PER_MINUTE", 120),
		Burst:     p.positiveInt("AMCP_RATE_LIMIT_BURST", 20),
	}

	if cfg.Pool.MaxIdleConns > cfg.Pool.MaxOpenConns {
		p.errs = append(p.errs, errors.New("AMCP_POOL_MAX_IDLE_CONNS: must not exceed AMCP_POOL_MAX_OPEN_CONNS"))
	}

	if err := cfg.LogLevel.UnmarshalText([]byte(valueOr(getenv("AMCP_LOG_LEVEL"), defaultLogLevel))); err != nil {
		p.errs = append(p.errs, errors.New("AMCP_LOG_LEVEL: must be one of debug, info, warn, error"))
	}

	if err := errors.Join(p.errs...); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// parser collects every problem instead of stopping at the first one.
// Error messages name the variable but never echo secret values.
type parser struct {
	getenv func(string) string
	errs   []error
}

func (p *parser) required(name string) string {
	v := strings.TrimSpace(p.getenv(name))
	if v == "" {
		p.errs = append(p.errs, fmt.Errorf("%s: required", name))
	}
	return v
}

func (p *parser) key32(name string) []byte {
	raw := p.required(name)
	if raw == "" {
		return nil
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(key) != 32 {
		p.errs = append(p.errs, fmt.Errorf("%s: must be 32 bytes, base64 encoded (generate with: openssl rand -base64 32)", name))
		return nil
	}
	return key
}

func (p *parser) duration(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(p.getenv(name))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		p.errs = append(p.errs, fmt.Errorf("%s: invalid duration %q", name, raw))
	case d <= 0:
		p.errs = append(p.errs, fmt.Errorf("%s: must be positive", name))
	default:
		return d
	}
	return def
}

func (p *parser) positiveInt(name string, def int) int {
	raw := strings.TrimSpace(p.getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		p.errs = append(p.errs, fmt.Errorf("%s: must be a positive integer", name))
		return def
	}
	return n
}

func (p *parser) nonNegativeInt(name string, def int) int {
	raw := strings.TrimSpace(p.getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		p.errs = append(p.errs, fmt.Errorf("%s: must be zero or a positive integer", name))
		return def
	}
	return n
}

func (p *parser) boolean(name string) bool {
	raw := strings.TrimSpace(p.getenv(name))
	if raw == "" {
		return false
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		p.errs = append(p.errs, fmt.Errorf("%s: must be true or false", name))
	}
	return b
}

func valueOr(v, def string) string {
	if v = strings.TrimSpace(v); v == "" {
		return def
	}
	return v
}
