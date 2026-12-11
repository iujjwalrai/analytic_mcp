//go:build integration

package platformdb_test

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"analytic_mcp/internal/platformdb"
	"analytic_mcp/internal/testutil/pgtest"
)

func TestMigrateIsIdempotentAndCreatesSchema(t *testing.T) {
	ctx := context.Background()
	env, err := pgtest.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Terminate(ctx) })

	db, err := platformdb.Open(ctx, env.PlatformDSN())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for i := range 2 {
		if err := platformdb.Migrate(ctx, db, logger); err != nil {
			t.Fatalf("Migrate run %d: %v", i+1, err)
		}
	}

	for _, table := range []string{
		"organizations", "users", "organization_members", "org_admin_keys",
		"database_connections", "agent_credentials", "audit_events",
	} {
		var exists bool
		if err := db.QueryRowContext(ctx, `SELECT to_regclass('public.' || $1) IS NOT NULL`, table).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("table %s missing after migrate", table)
		}
	}

	t.Run("bad password error does not echo the DSN password", func(t *testing.T) {
		dsn := env.DSN(pgtest.OwnerUser, "wrong-password-xyz", pgtest.PlatformDatabase)
		_, err := platformdb.Open(ctx, dsn)
		if err == nil {
			t.Fatal("Open with wrong password succeeded")
		}
		if strings.Contains(err.Error(), "wrong-password-xyz") {
			t.Errorf("error leaks password: %v", err)
		}
	})

	t.Run("unparseable DSN error does not echo the DSN", func(t *testing.T) {
		_, err := platformdb.Open(ctx, "postgres://u:leaky-secret@host:notaport/db")
		if err == nil || strings.Contains(err.Error(), "leaky-secret") {
			t.Errorf("Open error = %v, want an error without the password", err)
		}
	})
}
