//go:build integration

package organization_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/organization"
	"analytic_mcp/internal/testutil/pgtest"
)

func TestCreateOrganization(t *testing.T) {
	ctx := context.Background()
	env, err := pgtest.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Terminate(ctx) })
	db, err := env.MigratedPlatform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	svc := organization.NewService(db)

	org, key, err := svc.Create(ctx, "  Acme Corp  ")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if org.Name != "Acme Corp" || org.ID == "" {
		t.Errorf("org = %+v, want trimmed name and an id", org)
	}
	if kind, ok := auth.KindOf(key); !ok || kind != auth.KindAdmin {
		t.Errorf("key %q is not an admin key", key)
	}

	var storedHash []byte
	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT key_hash, count(*) OVER () FROM org_admin_keys WHERE organization_id = $1`, org.ID,
	).Scan(&storedHash, &count); err != nil {
		t.Fatalf("reading admin key: %v", err)
	}
	if count != 1 {
		t.Errorf("admin keys = %d, want 1", count)
	}
	if !bytes.Equal(storedHash, auth.HashKey(key)) {
		t.Error("stored hash does not match the returned key")
	}
	if bytes.Contains(storedHash, []byte(key)) {
		t.Error("plaintext key stored")
	}

	t.Run("invalid names are rejected and nothing is saved", func(t *testing.T) {
		for _, name := range []string{"", "   ", strings.Repeat("x", 201)} {
			if _, _, err := svc.Create(ctx, name); !errors.Is(err, organization.ErrInvalidName) {
				t.Errorf("Create(%q) error = %v, want ErrInvalidName", name, err)
			}
		}
		var orgs int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM organizations`).Scan(&orgs); err != nil {
			t.Fatal(err)
		}
		if orgs != 1 {
			t.Errorf("organizations = %d, want 1", orgs)
		}
	})
}
