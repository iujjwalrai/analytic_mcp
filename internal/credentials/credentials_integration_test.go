//go:build integration

package credentials_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/config"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/credentials"
	"analytic_mcp/internal/crypto"
	"analytic_mcp/internal/organization"
	"analytic_mcp/internal/testutil/pgtest"
)

func TestCredentials(t *testing.T) {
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

	sealer, err := crypto.NewSealer(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	guard := connections.NewGuard(config.NetworkPolicy{AllowLoopback: true})
	repo := connections.NewRepository(db)
	manager := connections.NewManager(repo, sealer, guard, config.DefaultPoolSettings(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = manager.CloseAll() })
	conns := connections.NewService(repo, manager, sealer, guard)
	svc := credentials.NewService(db, conns)

	orgs := organization.NewService(db)
	orgA, _, err := orgs.Create(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	orgB, _, err := orgs.Create(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	register := func(org, name string) string {
		c, err := conns.Register(ctx, org, connections.DatabaseConfig{
			Name: name, Host: env.Host, Port: env.Port, Database: pgtest.ShopDatabase,
			Username: pgtest.ReaderUser, Password: pgtest.ReaderPassword, SSLMode: connections.SSLDisable,
		})
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	connA := register(orgA.ID, "shop")
	connB := register(orgB.ID, "shop")

	t.Run("defaults: every scope, 90 days, key shown once and stored hashed", func(t *testing.T) {
		before := time.Now()
		c, key, err := svc.Create(ctx, orgA.ID, credentials.CreateInput{Name: "  claude  "})
		if err != nil {
			t.Fatal(err)
		}
		if c.Name != "claude" || !slices.Equal(c.Scopes, auth.AllScopes) || c.ConnectionID != "" {
			t.Errorf("credential = %+v", c)
		}
		if d := c.ExpiresAt.Sub(before); d < 89*24*time.Hour || d > 91*24*time.Hour {
			t.Errorf("expires in %v, want ~90 days", d)
		}
		if kind, ok := auth.KindOf(key); !ok || kind != auth.KindAgent {
			t.Errorf("key %q is not an agent key", key)
		}
		var hash []byte
		if err := db.QueryRowContext(ctx, `SELECT credential_hash FROM agent_credentials WHERE id = $1`, c.ID).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(hash, auth.HashKey(key)) {
			t.Error("stored hash does not match the key")
		}

		p, err := svc.Authenticate(ctx, key)
		if err != nil {
			t.Fatalf("Authenticate: %v", err)
		}
		if p.Kind != auth.KindAgent || p.OrganizationID != orgA.ID || p.CredentialID != c.ID || p.ConnectionID != "" ||
			!p.HasScope(auth.ScopeQueryExecute) || !p.ExpiresAt.Equal(c.ExpiresAt) {
			t.Errorf("principal = %+v", p)
		}
	})

	t.Run("pinned, narrowed scope and custom expiry", func(t *testing.T) {
		c, key, err := svc.Create(ctx, orgA.ID, credentials.CreateInput{
			Name: "pinned", ConnectionID: connA, Scopes: []string{auth.ScopeSchemaRead, auth.ScopeSchemaRead}, ExpiresInDays: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if c.ConnectionID != connA || !slices.Equal(c.Scopes, []string{auth.ScopeSchemaRead}) {
			t.Errorf("credential = %+v", c)
		}
		p, err := svc.Authenticate(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if p.ConnectionID != connA || p.HasScope(auth.ScopeQueryExecute) {
			t.Errorf("principal = %+v", p)
		}
	})

	t.Run("invalid input saves nothing", func(t *testing.T) {
		var before int
		_ = db.QueryRowContext(ctx, `SELECT count(*) FROM agent_credentials`).Scan(&before)
		for name, in := range map[string]credentials.CreateInput{
			"blank name":                            {Name: "  "},
			"long name":                             {Name: string(bytes.Repeat([]byte{'x'}, 101))},
			"unknown scope":                         {Name: "x", Scopes: []string{"admin"}},
			"zero days is default, negative is not": {Name: "x", ExpiresInDays: -1},
			"over a year":                           {Name: "x", ExpiresInDays: 366},
		} {
			var ve *connections.ValidationError
			if _, _, err := svc.Create(ctx, orgA.ID, in); !errors.As(err, &ve) {
				t.Errorf("%s: err = %v, want ValidationError", name, err)
			}
		}
		for name, connID := range map[string]string{
			"other org's connection": connB,
			"unknown connection":     "00000000-0000-4000-8000-000000000000",
			"malformed connection":   "nope",
		} {
			if _, _, err := svc.Create(ctx, orgA.ID, credentials.CreateInput{Name: "x", ConnectionID: connID}); !errors.Is(err, connections.ErrNotFound) {
				t.Errorf("%s: err = %v, want connections.ErrNotFound", name, err)
			}
		}
		var after int
		_ = db.QueryRowContext(ctx, `SELECT count(*) FROM agent_credentials`).Scan(&after)
		if after != before {
			t.Errorf("credentials went from %d to %d", before, after)
		}
	})

	t.Run("revoked connection cannot be pinned", func(t *testing.T) {
		gone := register(orgA.ID, "gone")
		if err := conns.Revoke(ctx, orgA.ID, gone); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.Create(ctx, orgA.ID, credentials.CreateInput{Name: "x", ConnectionID: gone}); !errors.Is(err, connections.ErrNotFound) {
			t.Errorf("err = %v, want connections.ErrNotFound", err)
		}
	})

	t.Run("revoked, expired, unknown and admin keys are refused", func(t *testing.T) {
		revoked, revokedKey, err := svc.Create(ctx, orgA.ID, credentials.CreateInput{Name: "revoked"})
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Revoke(ctx, orgA.ID, revoked.ID); err != nil {
			t.Fatal(err)
		}
		expired, expiredKey, err := svc.Create(ctx, orgA.ID, credentials.CreateInput{Name: "expired"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE agent_credentials SET expires_at = now() - interval '1 second' WHERE id = $1`, expired.ID); err != nil {
			t.Fatal(err)
		}
		unknown, _, _ := auth.GenerateKey(auth.KindAgent)
		adminKey, _, _ := auth.GenerateKey(auth.KindAdmin)
		for name, k := range map[string]string{
			"revoked": revokedKey, "expired": expiredKey, "unknown": unknown, "admin key": adminKey, "empty": "", "garbage": "amcp_agent_",
		} {
			if _, err := svc.Authenticate(ctx, k); !errors.Is(err, auth.ErrUnauthenticated) {
				t.Errorf("%s: err = %v, want ErrUnauthenticated", name, err)
			}
		}
	})

	t.Run("list and revoke are scoped to the organization", func(t *testing.T) {
		c, _, err := svc.Create(ctx, orgB.ID, credentials.CreateInput{Name: "b-key"})
		if err != nil {
			t.Fatal(err)
		}
		listA, err := svc.List(ctx, orgA.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range listA {
			if x.OrganizationID != orgA.ID {
				t.Errorf("org A list contains %+v", x)
			}
		}
		if err := svc.Revoke(ctx, orgA.ID, c.ID); !errors.Is(err, credentials.ErrNotFound) {
			t.Errorf("cross-org revoke: err = %v, want ErrNotFound", err)
		}
		if err := svc.Revoke(ctx, orgB.ID, c.ID); err != nil {
			t.Errorf("own revoke: %v", err)
		}
		if err := svc.Revoke(ctx, orgB.ID, c.ID); !errors.Is(err, credentials.ErrNotFound) {
			t.Errorf("second revoke: err = %v, want ErrNotFound", err)
		}
		listB, err := svc.List(ctx, orgB.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(listB) != 1 || listB[0].RevokedAt == nil {
			t.Errorf("org B list = %+v, want the one revoked key", listB)
		}
	})
}
