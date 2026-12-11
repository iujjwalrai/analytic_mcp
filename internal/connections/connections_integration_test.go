//go:build integration

package connections_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

	"analytic_mcp/internal/config"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/crypto"
	"analytic_mcp/internal/organization"
	"analytic_mcp/internal/testutil/pgtest"
)

var (
	env        *pgtest.Env
	platformDB *sql.DB
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	if env, err = pgtest.Start(ctx); err != nil {
		panic(err)
	}
	if platformDB, err = env.MigratedPlatform(ctx); err != nil {
		_ = env.Terminate(ctx)
		panic(err)
	}
	code := m.Run()
	_ = platformDB.Close()
	_ = env.Terminate(ctx)
	os.Exit(code)
}

type fixture struct {
	svc     *connections.Service
	manager *connections.Manager
	logs    *bytes.Buffer
	orgA    string
	orgB    string
}

// newFixture wires the real services with loopback allowed (the container is on localhost)
// and two fresh organizations.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()

	sealer, err := crypto.NewSealer(bytes.Repeat([]byte{42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	guard := connections.NewGuard(config.NetworkPolicy{AllowLoopback: true})
	limits := config.DefaultPoolSettings()
	repo := connections.NewRepository(platformDB)
	manager := connections.NewManager(repo, sealer, guard, limits, logger)
	t.Cleanup(func() { _ = manager.CloseAll() })

	orgs := organization.NewService(platformDB)
	a, _, err := orgs.Create(ctx, "org-a "+t.Name())
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := orgs.Create(ctx, "org-b "+t.Name())
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{
		svc:     connections.NewService(repo, manager, sealer, guard),
		manager: manager,
		logs:    &logs.Buffer,
		orgA:    a.ID,
		orgB:    b.ID,
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func readerConfig(name string) connections.DatabaseConfig {
	return connections.DatabaseConfig{
		Name:     name,
		Host:     env.Host,
		Port:     env.Port,
		Database: pgtest.ShopDatabase,
		Username: pgtest.ReaderUser,
		Password: pgtest.ReaderPassword,
		SSLMode:  connections.SSLDisable,
	}
}

func countConnections(t *testing.T, orgID string) int {
	t.Helper()
	var n int
	if err := platformDB.QueryRow(`SELECT count(*) FROM database_connections WHERE organization_id = $1`, orgID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRegisterAndUse(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	conn, err := f.svc.Register(ctx, f.orgA, readerConfig("shop"))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if conn.Status != connections.StatusActive || conn.Engine != connections.EnginePostgres || conn.OrganizationID != f.orgA {
		t.Errorf("unexpected connection: %+v", conn)
	}

	t.Run("password is encrypted at rest", func(t *testing.T) {
		var sealed []byte
		if err := platformDB.QueryRow(`SELECT encrypted_credentials FROM database_connections WHERE id = $1`, conn.ID).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		if len(sealed) == 0 || bytes.Contains(sealed, []byte(pgtest.ReaderPassword)) {
			t.Error("encrypted_credentials is empty or contains the plaintext password")
		}
	})

	t.Run("pool works and is reused", func(t *testing.T) {
		db1, err := f.manager.DB(ctx, f.orgA, conn.ID)
		if err != nil {
			t.Fatalf("DB: %v", err)
		}
		var orders int
		if err := db1.QueryRowContext(ctx, `SELECT count(*) FROM orders`).Scan(&orders); err != nil {
			t.Fatalf("query through pool: %v", err)
		}
		if orders != 300 {
			t.Errorf("orders = %d, want 300", orders)
		}
		db2, err := f.manager.DB(ctx, f.orgA, conn.ID)
		if err != nil {
			t.Fatal(err)
		}
		if db1 != db2 {
			t.Error("second DB call opened a new pool instead of reusing it")
		}
		if max := db1.Stats().MaxOpenConnections; max != config.DefaultPoolSettings().MaxOpenConns {
			t.Errorf("MaxOpenConnections = %d, want %d", max, config.DefaultPoolSettings().MaxOpenConns)
		}
	})

	t.Run("concurrent first use opens a single pool", func(t *testing.T) {
		c2, err := f.svc.Register(ctx, f.orgA, readerConfig("shop-concurrent"))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		pools := make([]*sql.DB, 20)
		for i := range pools {
			wg.Go(func() {
				db, err := f.manager.DB(ctx, f.orgA, c2.ID)
				if err != nil {
					t.Error(err)
				}
				pools[i] = db
			})
		}
		wg.Wait()
		for _, p := range pools[1:] {
			if p != pools[0] {
				t.Fatal("concurrent callers received different pools")
			}
		}
	})

	t.Run("test endpoint succeeds", func(t *testing.T) {
		if err := f.svc.Test(ctx, f.orgA, conn.ID); err != nil {
			t.Errorf("Test: %v", err)
		}
	})

	t.Run("list and get are scoped to the organization", func(t *testing.T) {
		got, err := f.svc.Get(ctx, f.orgA, conn.ID)
		if err != nil || got.ID != conn.ID {
			t.Errorf("Get own = %+v, %v", got, err)
		}
		listA, err := f.svc.List(ctx, f.orgA)
		if err != nil || len(listA) == 0 {
			t.Errorf("List own = %d items, %v", len(listA), err)
		}
		listB, err := f.svc.List(ctx, f.orgB)
		if err != nil || len(listB) != 0 {
			t.Errorf("List other org = %d items, %v; want 0", len(listB), err)
		}
	})

	t.Run("duplicate name in the same organization is rejected", func(t *testing.T) {
		if _, err := f.svc.Register(ctx, f.orgA, readerConfig("shop")); !errors.Is(err, connections.ErrDuplicateName) {
			t.Errorf("Register duplicate = %v, want ErrDuplicateName", err)
		}
	})

	t.Run("same name in another organization is allowed", func(t *testing.T) {
		if _, err := f.svc.Register(ctx, f.orgB, readerConfig("shop")); err != nil {
			t.Errorf("Register in org B: %v", err)
		}
	})
}

func TestCrossOrganizationAccessIsDenied(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	conn, err := f.svc.Register(ctx, f.orgA, readerConfig("shop"))
	if err != nil {
		t.Fatal(err)
	}
	// Warm the pool for org A so the cached path is exercised too.
	if _, err := f.manager.DB(ctx, f.orgA, conn.ID); err != nil {
		t.Fatal(err)
	}

	checks := map[string]func() error{
		"manager.DB": func() error { _, err := f.manager.DB(ctx, f.orgB, conn.ID); return err },
		"Get":        func() error { _, err := f.svc.Get(ctx, f.orgB, conn.ID); return err },
		"Test":       func() error { return f.svc.Test(ctx, f.orgB, conn.ID) },
		"Revoke":     func() error { return f.svc.Revoke(ctx, f.orgB, conn.ID) },
	}
	for name, check := range checks {
		if err := check(); !errors.Is(err, connections.ErrNotFound) {
			t.Errorf("%s from other org = %v, want ErrNotFound", name, err)
		}
	}
	// Org A's connection must be untouched by org B's revoke attempt.
	if err := f.svc.Test(ctx, f.orgA, conn.ID); err != nil {
		t.Errorf("owner Test after foreign revoke attempt: %v", err)
	}
}

func TestMalformedIDsAreNotFound(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, id := range []string{"", "conn_123", "'; DROP TABLE database_connections; --", "00000000-0000-0000-0000-000000000000"} {
		if _, err := f.manager.DB(ctx, f.orgA, id); !errors.Is(err, connections.ErrNotFound) {
			t.Errorf("DB(%q) = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := f.svc.Register(ctx, "not-a-uuid", readerConfig("x")); !errors.Is(err, connections.ErrNotFound) {
		t.Errorf("Register with malformed org = %v, want ErrNotFound", err)
	}
}

func TestRegisterFailuresSaveNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	wrongPassword := readerConfig("bad-password")
	wrongPassword.Password = "definitely-wrong-pw"

	missingDB := readerConfig("missing-db")
	missingDB.Database = "no_such_db"

	closedPort := readerConfig("closed-port")
	closedPort.Port = 1

	metadata := readerConfig("metadata")
	metadata.Host = "169.254.169.254"

	privateNet := readerConfig("private")
	privateNet.Host = "10.255.255.1"

	invalid := readerConfig("")

	cases := map[string]struct {
		cfg  connections.DatabaseConfig
		want error
	}{
		"wrong password":        {wrongPassword, connections.ErrAuthFailed},
		"database missing":      {missingDB, connections.ErrRejected},
		"nothing listening":     {closedPort, connections.ErrUnreachable},
		"cloud metadata host":   {metadata, connections.ErrBlockedDestination},
		"private network host":  {privateNet, connections.ErrBlockedDestination},
		"invalid configuration": {invalid, nil}, // checked as ValidationError below
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := f.svc.Register(ctx, f.orgA, tc.cfg)
			if tc.want == nil {
				var ve *connections.ValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("Register = %v, want ValidationError", err)
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("Register = %v, want %v", err, tc.want)
			}
		})
	}

	if n := countConnections(t, f.orgA); n != 0 {
		t.Errorf("connections saved after failures = %d, want 0", n)
	}
	if strings.Contains(f.logs.String(), "definitely-wrong-pw") {
		t.Error("logs contain the submitted password")
	}
}

func TestRevokeStopsAccessAndClosesPool(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	conn, err := f.svc.Register(ctx, f.orgA, readerConfig("shop"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := f.manager.DB(ctx, f.orgA, conn.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.svc.Revoke(ctx, f.orgA, conn.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if err := db.PingContext(ctx); err == nil {
		t.Error("old pool still usable after revoke")
	}
	if _, err := f.manager.DB(ctx, f.orgA, conn.ID); !errors.Is(err, connections.ErrNotFound) {
		t.Errorf("DB after revoke = %v, want ErrNotFound", err)
	}
	if err := f.svc.Revoke(ctx, f.orgA, conn.ID); !errors.Is(err, connections.ErrNotFound) {
		t.Errorf("second Revoke = %v, want ErrNotFound", err)
	}
	got, err := f.svc.Get(ctx, f.orgA, conn.ID)
	if err != nil || got.Status != connections.StatusRevoked {
		t.Errorf("Get after revoke = %+v, %v; want status revoked", got, err)
	}
	// A revoked name can be registered again.
	if _, err := f.svc.Register(ctx, f.orgA, readerConfig("shop")); err != nil {
		t.Errorf("re-register revoked name: %v", err)
	}
}

func TestStoredCredentialsBoundToTheirRow(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, err := f.svc.Register(ctx, f.orgA, readerConfig("a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.svc.Register(ctx, f.orgA, readerConfig("b"))
	if err != nil {
		t.Fatal(err)
	}
	// Copy a's sealed credentials onto b: decryption must fail because the id is bound in.
	if _, err := platformDB.Exec(`UPDATE database_connections SET encrypted_credentials =
		(SELECT encrypted_credentials FROM database_connections WHERE id = $1) WHERE id = $2`, a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.DB(ctx, f.orgA, b.ID); err == nil {
		t.Error("swapped credentials were accepted")
	}
}

func TestLogsNeverContainPasswords(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	cfg := readerConfig("x")
	cfg.Password = "super-secret-pw-123"
	_, _ = f.svc.Register(ctx, f.orgA, cfg) // fails auth; we only inspect the logs

	dec := json.NewDecoder(strings.NewReader(f.logs.String()))
	for dec.More() {
		var line map[string]any
		if err := dec.Decode(&line); err != nil && err != io.EOF {
			t.Fatal(err)
		}
	}
	if strings.Contains(f.logs.String(), "super-secret-pw-123") {
		t.Errorf("logs contain password: %s", f.logs.String())
	}
	if !strings.Contains(f.logs.String(), "customer database connect failed") {
		t.Error("expected a connect-failure log line")
	}
}
