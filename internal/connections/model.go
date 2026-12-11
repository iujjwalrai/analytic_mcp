// Package connections registers customer databases and manages pools to them.
package connections

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Engine is the database product behind a connection.
type Engine string

const EnginePostgres Engine = "postgres"

// SSLMode is the TLS policy for a customer connection (subset of libpq sslmode).
type SSLMode string

const (
	SSLDisable    SSLMode = "disable"
	SSLRequire    SSLMode = "require"     // encrypted, certificate not verified
	SSLVerifyFull SSLMode = "verify-full" // encrypted, certificate and hostname verified
)

// Status is the lifecycle state of a connection.
type Status string

const (
	StatusActive  Status = "active"
	StatusRevoked Status = "revoked"
)

// Errors returned to callers. Messages are safe to show to API and MCP clients.
var (
	ErrNotFound           = errors.New("connection not found")
	ErrDuplicateName      = errors.New("a connection with this name already exists")
	ErrBlockedDestination = errors.New("database host is not an allowed destination")
	ErrUnreachable        = errors.New("database is unreachable")
	ErrAuthFailed         = errors.New("database rejected the credentials")
	ErrRejected           = errors.New("database rejected the connection")
)

// ValidationError reports an invalid DatabaseConfig field. Safe to show to clients.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Message }

// DatabaseConfig is the input for registering a connection. Password is plaintext
// only in memory; it is sealed before storage.
type DatabaseConfig struct {
	Name     string
	Host     string
	Port     int
	Database string
	Username string
	Password string
	SSLMode  SSLMode
}

// String hides the password from %v and logs.
func (c DatabaseConfig) String() string {
	return fmt.Sprintf("DatabaseConfig{Name:%s Host:%s Port:%d Database:%s Username:%s Password:[redacted] SSLMode:%s}",
		c.Name, c.Host, c.Port, c.Database, c.Username, c.SSLMode)
}

// Normalize trims whitespace and fills defaults.
func (c DatabaseConfig) Normalize() DatabaseConfig {
	c.Name = strings.TrimSpace(c.Name)
	c.Host = strings.TrimSpace(c.Host)
	c.Database = strings.TrimSpace(c.Database)
	c.Username = strings.TrimSpace(c.Username)
	if c.Port == 0 {
		c.Port = 5432
	}
	if c.SSLMode == "" {
		c.SSLMode = SSLRequire
	}
	return c
}

// Validate checks every field and returns the first problem as a *ValidationError.
func (c DatabaseConfig) Validate() error {
	switch {
	case !lengthBetween(c.Name, 1, 100):
		return &ValidationError{"name", "must be 1-100 characters"}
	case !lengthBetween(c.Host, 1, 253):
		return &ValidationError{"host", "must be 1-253 characters"}
	case strings.ContainsAny(c.Host, "/\\ \t\r\n@?#,="):
		// Rejects unix socket paths and anything that could smuggle extra connection parameters.
		return &ValidationError{"host", "must be a hostname or IP address"}
	case c.Port < 1 || c.Port > 65535:
		return &ValidationError{"port", "must be between 1 and 65535"}
	case !lengthBetween(c.Database, 1, 63):
		return &ValidationError{"database", "must be 1-63 characters"}
	case !lengthBetween(c.Username, 1, 63):
		return &ValidationError{"username", "must be 1-63 characters"}
	case c.Password == "" || len(c.Password) > 1024:
		return &ValidationError{"password", "must be 1-1024 bytes"}
	}
	switch c.SSLMode {
	case SSLDisable, SSLRequire, SSLVerifyFull:
	default:
		return &ValidationError{"ssl_mode", "must be one of disable, require, verify-full"}
	}
	return nil
}

func lengthBetween(s string, lo, hi int) bool {
	n := utf8.RuneCountInString(s)
	return n >= lo && n <= hi
}

// Connection is a registered customer database. It never carries the password.
type Connection struct {
	ID             string
	OrganizationID string
	Name           string
	Engine         Engine
	Host           string
	Port           int
	Database       string
	Username       string
	SSLMode        SSLMode
	Status         Status
	CreatedAt      time.Time
	UpdatedAt      time.Time
}
