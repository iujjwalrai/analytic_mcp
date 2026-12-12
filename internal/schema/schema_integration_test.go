//go:build integration

package schema_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"analytic_mcp/internal/config"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/crypto"
	"analytic_mcp/internal/organization"
	"analytic_mcp/internal/schema"
	"analytic_mcp/internal/testutil/pgtest"
)

var env *pgtest.Env

func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	if env, err = pgtest.Start(ctx); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = env.Terminate(ctx)
	os.Exit(code)
}

type fixture struct {
	svc    *schema.Service
	orgA   string
	orgB   string
	connID string
}

// newFixture registers the shop database (as amcp_reader) for a fresh org and returns a
// schema service backed by the real connection manager.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	platform, err := env.MigratedPlatform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = platform.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sealer, err := crypto.NewSealer(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	guard := connections.NewGuard(config.NetworkPolicy{AllowLoopback: true})
	repo := connections.NewRepository(platform)
	manager := connections.NewManager(repo, sealer, guard, config.DefaultPoolSettings(), logger)
	t.Cleanup(func() { _ = manager.CloseAll() })
	conns := connections.NewService(repo, manager, sealer, guard)

	orgs := organization.NewService(platform)
	a, _, err := orgs.Create(ctx, "a "+t.Name())
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := orgs.Create(ctx, "b "+t.Name())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := conns.Register(ctx, a.ID, connections.DatabaseConfig{
		Name: "shop", Host: env.Host, Port: env.Port, Database: pgtest.ShopDatabase,
		Username: pgtest.ReaderUser, Password: pgtest.ReaderPassword, SSLMode: connections.SSLDisable,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := schema.NewService(manager, schema.NewPostgresInspector(), time.Hour, logger)
	return &fixture{svc: svc, orgA: a.ID, orgB: b.ID, connID: conn.ID}
}

// TestIntrospectShop runs against the sample fixture plus a few objects added here:
// a table the reader cannot select (and a foreign key pointing at it) and an expression index.
func TestIntrospectShop(t *testing.T) {
	ctx := context.Background()
	owner := env.OpenOwner(t, pgtest.ShopDatabase)
	for _, stmt := range []string{
		`CREATE TABLE payroll (id int PRIMARY KEY, salary numeric NOT NULL)`,
		`REVOKE SELECT ON payroll FROM amcp_reader`, // default privileges had granted it
		`ALTER TABLE customers ADD COLUMN payroll_id int REFERENCES payroll (id)`,
		`CREATE INDEX customers_lower_email_idx ON customers (lower(email))`,
		`ANALYZE`,
	} {
		if _, err := owner.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	f := newFixture(t)

	t.Run("schemas: only public is visible", func(t *testing.T) {
		got, err := f.svc.ListSchemas(ctx, f.orgA, f.connID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Name != "public" {
			t.Fatalf("schemas = %+v, want only public (internal has no USAGE, system schemas hidden)", got)
		}
	})

	t.Run("tables: readable tables and the view, nothing else", func(t *testing.T) {
		got, err := f.svc.ListTables(ctx, f.orgA, f.connID, "public")
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		kinds := map[string]schema.Table{}
		for _, tb := range got {
			names = append(names, tb.Name)
			kinds[tb.Name] = tb
		}
		want := []string{"customers", "monthly_revenue", "order_items", "orders", "payments", "products"}
		if !slices.Equal(names, want) {
			t.Fatalf("tables = %v, want %v (payroll must be hidden)", names, want)
		}
		if kinds["monthly_revenue"].Kind != schema.KindView || kinds["monthly_revenue"].EstimatedRows != -1 {
			t.Errorf("monthly_revenue = %+v, want a view with estimate -1", kinds["monthly_revenue"])
		}
		if kinds["orders"].EstimatedRows != 300 {
			t.Errorf("orders estimate = %d, want 300 after ANALYZE", kinds["orders"].EstimatedRows)
		}
		if kinds["orders"].Description != "One row per customer order." {
			t.Errorf("orders description = %q", kinds["orders"].Description)
		}
	})

	t.Run("describe products: native types, nullability, unique index", func(t *testing.T) {
		def, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "public", "products")
		if err != nil {
			t.Fatal(err)
		}
		price := column(t, def, "price")
		if price.Type != "numeric(10,2)" || price.Nullable {
			t.Errorf("price = %+v, want numeric(10,2) NOT NULL", price)
		}
		if id := column(t, def, "id"); id.Default == "" {
			t.Errorf("id default empty, want the sequence default")
		}
		if !slices.Equal(def.PrimaryKey, []string{"id"}) {
			t.Errorf("primary key = %v, want [id]", def.PrimaryKey)
		}
		if ix := index(t, def, "products_sku_key"); !ix.Unique || ix.Primary || !slices.Equal(ix.Columns, []string{"sku"}) {
			t.Errorf("sku index = %+v", ix)
		}
	})

	t.Run("describe order_items: composite key and two foreign keys", func(t *testing.T) {
		def, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "", "order_items") // "" means public
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(def.PrimaryKey, []string{"order_id", "product_id"}) {
			t.Errorf("primary key = %v", def.PrimaryKey)
		}
		refs := map[string]string{}
		for _, fk := range def.ForeignKeys {
			refs[fk.Columns[0]] = fk.ReferencedTable + "." + fk.ReferencedColumns[0]
		}
		if refs["order_id"] != "orders.id" || refs["product_id"] != "products.id" || len(refs) != 2 {
			t.Errorf("foreign keys = %v", refs)
		}
	})

	t.Run("describe orders: comment on column, indexes", func(t *testing.T) {
		def, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "public", "orders")
		if err != nil {
			t.Fatal(err)
		}
		if c := column(t, def, "status"); c.Description != "pending, completed or cancelled" || c.Type != "text" {
			t.Errorf("status = %+v", c)
		}
		if ix := index(t, def, "orders_pkey"); !ix.Primary || ix.Method != "btree" {
			t.Errorf("orders_pkey = %+v", ix)
		}
		if ix := index(t, def, "orders_ordered_at_idx"); !slices.Equal(ix.Columns, []string{"ordered_at"}) {
			t.Errorf("orders_ordered_at_idx = %+v", ix)
		}
	})

	t.Run("expression index shows the expression", func(t *testing.T) {
		def, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "public", "customers")
		if err != nil {
			t.Fatal(err)
		}
		if ix := index(t, def, "customers_lower_email_idx"); !slices.Equal(ix.Columns, []string{"lower(email)"}) {
			t.Errorf("expression index = %+v", ix)
		}
		if len(def.ForeignKeys) != 0 {
			t.Errorf("customers foreign keys = %+v, want none (the payroll FK points at a hidden table)", def.ForeignKeys)
		}
	})

	t.Run("relationships: four visible edges, hidden target dropped", func(t *testing.T) {
		rels, err := f.svc.GetRelationships(ctx, f.orgA, f.connID)
		if err != nil {
			t.Fatal(err)
		}
		var edges []string
		for _, r := range rels {
			edges = append(edges, r.FromTable+"->"+r.ToTable)
		}
		slices.Sort(edges)
		want := []string{"order_items->orders", "order_items->products", "orders->customers", "payments->orders"}
		if !slices.Equal(edges, want) {
			t.Errorf("relationships = %v, want %v", edges, want)
		}
	})

	t.Run("hidden objects are not found", func(t *testing.T) {
		if _, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "public", "payroll"); !errors.Is(err, schema.ErrTableNotFound) {
			t.Errorf("payroll = %v, want ErrTableNotFound", err)
		}
		if _, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "internal", "api_secrets"); !errors.Is(err, schema.ErrTableNotFound) {
			t.Errorf("internal.api_secrets = %v, want ErrTableNotFound", err)
		}
		if _, err := f.svc.ListTables(ctx, f.orgA, f.connID, "internal"); !errors.Is(err, schema.ErrSchemaNotFound) {
			t.Errorf("ListTables(internal) = %v, want ErrSchemaNotFound", err)
		}
		if _, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "pg_catalog", "pg_authid"); !errors.Is(err, schema.ErrTableNotFound) {
			t.Errorf("pg_catalog.pg_authid = %v, want ErrTableNotFound", err)
		}
	})

	t.Run("another organization cannot introspect", func(t *testing.T) {
		if _, err := f.svc.ListSchemas(ctx, f.orgB, f.connID); !errors.Is(err, connections.ErrNotFound) {
			t.Errorf("other org = %v, want connections.ErrNotFound", err)
		}
	})

	t.Run("cache serves old schema until refresh", func(t *testing.T) {
		if _, err := owner.ExecContext(ctx, `CREATE TABLE refunds (id int PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "public", "refunds"); !errors.Is(err, schema.ErrTableNotFound) {
			t.Fatalf("refunds before refresh = %v, want ErrTableNotFound (cached)", err)
		}
		if err := f.svc.Refresh(ctx, f.orgA, f.connID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.DescribeTable(ctx, f.orgA, f.connID, "public", "refunds"); err != nil {
			t.Errorf("refunds after refresh = %v, want found", err)
		}
	})
}

func column(t *testing.T, def schema.TableDefinition, name string) schema.Column {
	t.Helper()
	for _, c := range def.Columns {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("column %s missing from %s", name, def.Name)
	return schema.Column{}
}

func index(t *testing.T, def schema.TableDefinition, name string) schema.Index {
	t.Helper()
	for _, ix := range def.Indexes {
		if ix.Name == name {
			return ix
		}
	}
	t.Fatalf("index %s missing from %s", name, def.Name)
	return schema.Index{}
}
