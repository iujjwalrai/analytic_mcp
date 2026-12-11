//go:build integration

// Package pgtest starts a throwaway PostgreSQL container for integration tests.
// It holds two databases: "shop", seeded from tests/fixtures/sample.sql, and an empty
// "amcp_platform" for platform metadata.
package pgtest

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"analytic_mcp/internal/platformdb"
)

const (
	Image = "postgres:17-alpine"

	OwnerUser     = "sample_owner"
	OwnerPassword = "sample_owner_dev"
	ShopDatabase  = "shop"

	// ReaderUser is the read-only role created by sample.sql.
	ReaderUser     = "amcp_reader"
	ReaderPassword = "amcp_reader_dev"

	PlatformDatabase = "amcp_platform"
)

// Env describes a running test database server.
type Env struct {
	Container *tcpostgres.PostgresContainer
	Host      string // always a loopback address: tests need AMCP_ALLOW_LOOPBACK
	Port      int
}

// Start launches the container. Call Terminate when done (normally from TestMain).
func Start(ctx context.Context) (*Env, error) {
	c, err := tcpostgres.Run(ctx, Image,
		tcpostgres.WithDatabase(ShopDatabase),
		tcpostgres.WithUsername(OwnerUser),
		tcpostgres.WithPassword(OwnerPassword),
		tcpostgres.WithInitScripts(fixturePath("sample.sql")),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		return nil, fmt.Errorf("starting postgres container: %w", err)
	}
	env := &Env{Container: c}

	host, err := c.Host(ctx)
	if err != nil {
		return nil, env.terminateWith(ctx, fmt.Errorf("container host: %w", err))
	}
	if host == "localhost" {
		host = "127.0.0.1" // avoid ::1 vs 127.0.0.1 ambiguity with mapped ports
	}
	mapped, err := c.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return nil, env.terminateWith(ctx, fmt.Errorf("mapped port: %w", err))
	}
	env.Host, env.Port = host, int(mapped.Num())

	owner, err := sql.Open("pgx", env.DSN(OwnerUser, OwnerPassword, ShopDatabase))
	if err != nil {
		return nil, env.terminateWith(ctx, err)
	}
	defer func() { _ = owner.Close() }() // setup connection only
	if _, err := owner.ExecContext(ctx, "CREATE DATABASE "+PlatformDatabase); err != nil {
		return nil, env.terminateWith(ctx, fmt.Errorf("creating platform database: %w", err))
	}
	return env, nil
}

// DSN returns a URL for user on database (TLS disabled; the test server has none).
func (e *Env) DSN(user, password, database string) string {
	return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable",
		user, password, net.JoinHostPort(e.Host, strconv.Itoa(e.Port)), database)
}

// PlatformDSN is the owner DSN for the platform metadata database.
func (e *Env) PlatformDSN() string { return e.DSN(OwnerUser, OwnerPassword, PlatformDatabase) }

// Terminate stops and removes the container.
func (e *Env) Terminate(ctx context.Context) error {
	return testcontainers.TerminateContainer(e.Container)
}

func (e *Env) terminateWith(ctx context.Context, err error) error {
	_ = e.Terminate(ctx) // already failing; report the original error
	return err
}

// OpenOwner opens the shop database as its owner, for test setup and assertions.
func (e *Env) OpenOwner(t testing.TB, database string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", e.DSN(OwnerUser, OwnerPassword, database))
	if err != nil {
		t.Fatalf("opening %s: %v", database, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// MigratedPlatform opens the platform database and applies all migrations.
// Use it from an external (_test) package to avoid an import cycle with platformdb.
func (e *Env) MigratedPlatform(ctx context.Context) (*sql.DB, error) {
	db, err := platformdb.Open(ctx, e.PlatformDSN())
	if err != nil {
		return nil, err
	}
	if err := platformdb.Migrate(ctx, db, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		_ = db.Close() // already failing
		return nil, err
	}
	return db, nil
}

func fixturePath(name string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "tests", "fixtures", name)
}
