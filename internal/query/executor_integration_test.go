//go:build integration

package query_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"analytic_mcp/internal/config"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/crypto"
	"analytic_mcp/internal/organization"
	"analytic_mcp/internal/query"
	"analytic_mcp/internal/testutil/pgtest"
)

var (
	env      *pgtest.Env
	manager  *connections.Manager
	orgA     string
	orgB     string
	readerID string // shop as amcp_reader (read-only role)
	ownerID  string // shop as the owner, to prove the read-only transaction on its own
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	var err error
	if env, err = pgtest.Start(ctx); err != nil {
		panic(err)
	}
	code := func() int {
		if err := setup(ctx); err != nil {
			panic(err)
		}
		defer func() { _ = manager.CloseAll() }()
		return m.Run()
	}()
	_ = env.Terminate(ctx)
	os.Exit(code)
}

func setup(ctx context.Context) error {
	platform, err := env.MigratedPlatform(ctx)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sealer, err := crypto.NewSealer(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		return err
	}
	guard := connections.NewGuard(config.NetworkPolicy{AllowLoopback: true})
	repo := connections.NewRepository(platform)
	manager = connections.NewManager(repo, sealer, guard, config.DefaultPoolSettings(), logger)
	conns := connections.NewService(repo, manager, sealer, guard)

	orgs := organization.NewService(platform)
	a, _, err := orgs.Create(ctx, "a")
	if err != nil {
		return err
	}
	b, _, err := orgs.Create(ctx, "b")
	if err != nil {
		return err
	}
	orgA, orgB = a.ID, b.ID

	register := func(name, user, pw string) (string, error) {
		c, err := conns.Register(ctx, orgA, connections.DatabaseConfig{
			Name: name, Host: env.Host, Port: env.Port, Database: pgtest.ShopDatabase,
			Username: user, Password: pw, SSLMode: connections.SSLDisable,
		})
		return c.ID, err
	}
	if readerID, err = register("reader", pgtest.ReaderUser, pgtest.ReaderPassword); err != nil {
		return err
	}
	ownerID, err = register("owner", pgtest.OwnerUser, pgtest.OwnerPassword)
	return err
}

func executor(mutate func(*config.QueryLimits)) *query.Executor {
	limits := config.DefaultQueryLimits()
	if mutate != nil {
		mutate(&limits)
	}
	return query.NewExecutor(manager, limits, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func rowJSON(t *testing.T, row []any) string {
	t.Helper()
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTopProductsInNovember(t *testing.T) {
	res, v, err := executor(nil).Execute(context.Background(), orgA, readerID, `
		SELECT p.name, sum(oi.quantity * oi.unit_price) AS revenue
		FROM orders o
		JOIN order_items oi ON oi.order_id = o.id
		JOIN products p ON p.id = oi.product_id
		WHERE o.status = 'completed' AND o.ordered_at >= '2026-11-01' AND o.ordered_at < '2026-12-01'
		GROUP BY p.name ORDER BY revenue DESC LIMIT 5`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v.Fingerprint == "" {
		t.Error("missing fingerprint")
	}
	if strings.Join(res.Columns, ",") != "name,revenue" || res.RowCount != 5 || res.Truncated {
		t.Fatalf("result = %+v", res)
	}
	if got := rowJSON(t, res.Rows[0]); got != `["Laptop Pro 14","61459.00"]` {
		t.Errorf("top product = %s, want Laptop Pro 14 with exact numeric", got)
	}
}

func TestBindParameters(t *testing.T) {
	res, _, err := executor(nil).Execute(context.Background(), orgA, readerID,
		`SELECT count(*) FROM orders WHERE customer_id = $1 AND status = $2`, []any{3.0, "completed"})
	if err != nil {
		t.Fatal(err)
	}
	var want int64
	owner := env.OpenOwner(t, pgtest.ShopDatabase)
	if err := owner.QueryRow(`SELECT count(*) FROM orders WHERE customer_id = 3 AND status = 'completed'`).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if got := rowJSON(t, res.Rows[0]); got != "["+jsonInt(want)+"]" {
		t.Errorf("count = %s, want %d", got, want)
	}

	// A parameter is data, never SQL: an injection attempt is just a string that matches nothing.
	res, _, err = executor(nil).Execute(context.Background(), orgA, readerID,
		`SELECT count(*) FROM orders WHERE status = $1`, []any{"completed' OR '1'='1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := rowJSON(t, res.Rows[0]); got != "[0]" {
		t.Errorf("injection via parameter = %s, want [0]", got)
	}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestValueTypes(t *testing.T) {
	res, _, err := executor(nil).Execute(context.Background(), orgA, readerID, `
		SELECT 1::int4 AS i4, 2::int8 AS i8, 1.50::numeric(4,2) AS num, 'NaN'::float8 AS nan, 2.5::float8 AS f8,
		       true AS b, NULL::text AS n, DATE '2026-11-05' AS d,
		       TIMESTAMPTZ '2026-11-05 10:00:00+00' AS tz, TIMESTAMP '2026-11-05 10:00:00' AS ts,
		       '{"a": [1, 2]}'::jsonb AS j, '\xff00'::bytea AS bin,
		       '11111111-1111-1111-1111-111111111111'::uuid AS u, '{1,2}'::int[] AS arr,
		       interval '1 day' AS iv, 'héllo' AS t`, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for i, c := range res.Columns {
		b, _ := json.Marshal(res.Rows[0][i])
		got[c] = string(b)
	}
	want := map[string]string{
		"i4": `1`, "i8": `2`, "num": `"1.50"`, "nan": `"NaN"`, "f8": `2.5`, "b": `true`, "n": `null`,
		"d": `"2026-11-05"`, "ts": `"2026-11-05T10:00:00"`, "j": `{"a":[1,2]}`, "bin": `"/wA="`,
		"u": `"11111111-1111-1111-1111-111111111111"`, "arr": `"{1,2}"`, "iv": `"1 day"`, "t": `"héllo"`,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %s, want %s", k, got[k], w)
		}
	}
	// The exact zone rendering depends on the session time zone; the instant must match.
	var tz string
	_ = json.Unmarshal([]byte(got["tz"]), &tz)
	if parsed, err := time.Parse(time.RFC3339Nano, tz); err != nil || !parsed.Equal(time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("tz = %s, want 2026-11-05T10:00:00Z in RFC 3339", got["tz"])
	}
}

func TestRowLimit(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		maxRows       int
		sql           string
		wantRows      int
		wantTruncated bool
	}{
		{50, `SELECT * FROM orders ORDER BY id`, 50, true},
		{299, `SELECT id FROM orders`, 299, true},
		{300, `SELECT id FROM orders`, 300, false},            // exactly the limit: nothing cut
		{1000, `SELECT id FROM orders`, 300, false},           // spans several FETCH batches
		{1000, `SELECT id FROM orders LIMIT 200`, 200, false}, // a multiple of the batch size
		{1000, `SELECT * FROM orders WHERE false`, 0, false},
	}
	for _, tc := range cases {
		res, _, err := executor(func(l *config.QueryLimits) { l.MaxRows = tc.maxRows }).Execute(ctx, orgA, readerID, tc.sql, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		if res.RowCount != tc.wantRows || len(res.Rows) != tc.wantRows || res.Truncated != tc.wantTruncated {
			t.Errorf("max %d, %s: rows=%d truncated=%v, want rows=%d truncated=%v",
				tc.maxRows, tc.sql, res.RowCount, res.Truncated, tc.wantRows, tc.wantTruncated)
		}
		if res.Truncated && res.TruncatedReason != query.TruncatedMaxRows {
			t.Errorf("reason = %q, want max_rows", res.TruncatedReason)
		}
		if len(res.Columns) == 0 {
			t.Errorf("%s: no columns", tc.sql)
		}
	}
}

func TestByteLimit(t *testing.T) {
	res, _, err := executor(func(l *config.QueryLimits) { l.MaxBytes = 50_000 }).Execute(context.Background(), orgA, readerID,
		`SELECT repeat('x', 10000) FROM generate_series(1, 100)`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.TruncatedReason != query.TruncatedMaxBytes || res.RowCount != 4 {
		t.Fatalf("rows=%d truncated=%v reason=%q, want 4 rows cut by max_bytes", res.RowCount, res.Truncated, res.TruncatedReason)
	}
	b, _ := json.Marshal(res.Rows)
	if len(b) > 50_000 {
		t.Errorf("returned %d bytes of rows, over the 50000 limit", len(b))
	}
}

func TestOversizedRowIsRefusedBeforeItIsRead(t *testing.T) {
	ex := executor(nil)
	ctx := context.Background()

	// One 20 MB value is over the 8 MiB message cap: it is refused, not loaded and then cut.
	_, _, err := ex.Execute(ctx, orgA, readerID, `SELECT repeat('x', 20000000)`, nil)
	var rej *query.RejectedError
	if !errors.As(err, &rej) || !strings.Contains(rej.Reason, "larger than 8 MiB") {
		t.Fatalf("error = %v, want the row refused as larger than 8 MiB", err)
	}

	// The broken connection is discarded and the pool keeps working.
	if _, _, err := ex.Execute(ctx, orgA, readerID, `SELECT 1`, nil); err != nil {
		t.Fatalf("query after an oversized row: %v", err)
	}

	// A row under the cap is still read, then cut by the byte limit as before.
	res, _, err := ex.Execute(ctx, orgA, readerID, `SELECT repeat('x', 4000000)`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.TruncatedReason != query.TruncatedMaxBytes {
		t.Errorf("4 MB row: truncated=%v reason=%q, want cut by max_bytes", res.Truncated, res.TruncatedReason)
	}
}

// slowQuery really runs for a long time. Its estimated cost is far over the default
// limit, so tests that need it to run turn the cost check off.
const slowQuery = `SELECT count(*) FROM generate_series(1, 200000000)`

func TestCostLimit(t *testing.T) {
	ctx := context.Background()
	ex := executor(nil) // default limit: 1,000,000

	// Refused from the plan alone, without running: it would otherwise take seconds.
	start := time.Now()
	_, v, err := ex.Execute(ctx, orgA, readerID, slowQuery, nil)
	var rej *query.RejectedError
	if !errors.As(err, &rej) || !strings.Contains(rej.Reason, "over the limit of 1000000") {
		t.Fatalf("error = %v, want the estimated cost over the limit", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("refusal took %v; the query must not have run", elapsed)
	}
	if v.Fingerprint == "" {
		t.Error("a query refused by cost has no fingerprint for the audit log")
	}

	// A four-way cross join reads billions of rows, so it is refused; with a LIMIT the
	// plan stops early, its estimate is cheap, and it runs.
	cross := `SELECT a.id FROM orders a, orders b, orders c, orders d`
	if _, _, err := ex.Execute(ctx, orgA, readerID, `SELECT count(*) FROM (`+cross+`) x`, nil); !errors.As(err, &rej) {
		t.Errorf("cross join = %v, want refused by cost", err)
	}
	res, _, err := ex.Execute(ctx, orgA, readerID, cross+` LIMIT 3`, nil)
	if err != nil || res.RowCount != 3 {
		t.Fatalf("limited cross join = %+v, %v, want 3 rows", res, err)
	}

	// Parameters are planned too.
	if _, _, err := ex.Execute(ctx, orgA, readerID, `SELECT count(*) FROM orders WHERE customer_id = $1`, []any{3.0}); err != nil {
		t.Errorf("query with a parameter: %v", err)
	}

	// A lower limit refuses an ordinary join; 0 turns the check off.
	join := `SELECT count(*) FROM orders o JOIN order_items oi ON oi.order_id = o.id`
	if _, _, err := executor(func(l *config.QueryLimits) { l.MaxCost = 1 }).Execute(ctx, orgA, readerID, join, nil); !errors.As(err, &rej) {
		t.Errorf("join under a limit of 1 = %v, want refused", err)
	}
	if _, _, err := executor(func(l *config.QueryLimits) { l.MaxCost = 0 }).Execute(ctx, orgA, readerID, join, nil); err != nil {
		t.Errorf("join with the check off: %v", err)
	}
}

func TestTimeout(t *testing.T) {
	ex := executor(func(l *config.QueryLimits) { l.Timeout = 300 * time.Millisecond; l.MaxCost = 0 })
	start := time.Now()
	_, _, err := ex.Execute(context.Background(), orgA, readerID, slowQuery, nil)
	if !errors.Is(err, query.ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("timeout took %v", elapsed)
	}
	// The pool is still healthy afterwards.
	if _, _, err := ex.Execute(context.Background(), orgA, readerID, `SELECT 1`, nil); err != nil {
		t.Errorf("query after timeout: %v", err)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	ex := executor(func(l *config.QueryLimits) { l.MaxConcurrent = 1; l.Timeout = 2 * time.Second; l.MaxCost = 0 })
	var wg sync.WaitGroup
	wg.Go(func() { _, _, _ = ex.Execute(context.Background(), orgA, readerID, slowQuery, nil) })
	time.Sleep(200 * time.Millisecond) // let the slow query take the only slot

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := ex.Execute(ctx, orgA, readerID, `SELECT 1`, nil); !errors.Is(err, query.ErrBusy) {
		t.Errorf("second query = %v, want ErrBusy", err)
	}
	wg.Wait()
	if _, _, err := ex.Execute(context.Background(), orgA, readerID, `SELECT 1`, nil); err != nil {
		t.Errorf("after the slot is free: %v", err)
	}
}

func TestReadOnlyTransactionBlocksWritesEvenForAWriterRole(t *testing.T) {
	owner := env.OpenOwner(t, pgtest.ShopDatabase)
	for _, stmt := range []string{
		`CREATE TABLE scratch (id int)`,
		`CREATE FUNCTION bump() RETURNS int VOLATILE LANGUAGE sql AS 'INSERT INTO scratch VALUES (1) RETURNING id'`,
	} {
		if _, err := owner.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	// The validator refuses bump() because it is not an allowed built-in.
	_, _, err := executor(nil).Execute(context.Background(), orgA, ownerID, `SELECT bump()`, nil)
	var rej *query.RejectedError
	if !errors.As(err, &rej) || !strings.Contains(rej.Reason, "function bump() is not allowed") {
		t.Fatalf("validated error = %v, want the function rejected", err)
	}
	// Without the validator, only the read-only transaction stands between bump() and a
	// write, on a role that can write.
	_, err = executor(nil).RunUnvalidated(context.Background(), orgA, ownerID, `SELECT bump()`)
	if !errors.As(err, &rej) || !strings.Contains(rej.Reason, "read-only") {
		t.Fatalf("error = %v, want read-only rejection", err)
	}
	var n int
	if err := owner.QueryRow(`SELECT count(*) FROM scratch`).Scan(&n); err != nil || n != 0 {
		t.Errorf("scratch rows = %d (%v), want 0", n, err)
	}
}

func TestSessionLocksAreReleasedAfterEachQuery(t *testing.T) {
	ctx := context.Background()
	ex := executor(nil)
	// The validator refuses advisory locks; this proves the cleanup behind it. The rollback
	// alone would leave a session-level lock held on the pooled connection.
	if _, err := ex.RunUnvalidated(ctx, orgA, readerID, `SELECT pg_advisory_lock(424242), pg_advisory_lock_shared(424243)`); err != nil {
		t.Fatal(err)
	}
	owner := env.OpenOwner(t, pgtest.ShopDatabase)
	var held int
	if err := owner.QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objid IN (424242, 424243)`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Errorf("%d advisory locks still held after the query, want 0", held)
	}
}

func TestDatabaseErrorsAreSafeAndUseful(t *testing.T) {
	ex := executor(nil)
	ctx := context.Background()

	_, _, err := ex.Execute(ctx, orgA, readerID, `SELECT * FROM internal.api_secrets`, nil)
	var dbErr *query.DatabaseError
	if !errors.As(err, &dbErr) || dbErr.Code != "42501" {
		t.Fatalf("restricted schema = %v, want permission denied (42501)", err)
	}
	if strings.Contains(dbErr.Message, "do-not-leak") {
		t.Error("error leaks data")
	}

	_, _, err = ex.Execute(ctx, orgA, readerID, `SELECT nope FROM orders`, nil)
	if !errors.As(err, &dbErr) || dbErr.Code != "42703" {
		t.Fatalf("unknown column = %v, want 42703", err)
	}
	if dbErr.Position != 8 {
		t.Errorf("position = %d, want 8 (in the agent's SQL, not the cursor wrapper)", dbErr.Position)
	}
}

func TestRejectedQueriesNeverReachTheDatabase(t *testing.T) {
	_, v, err := executor(nil).Execute(context.Background(), orgA, readerID, `DELETE FROM orders`, nil)
	var rej *query.RejectedError
	if !errors.As(err, &rej) {
		t.Fatalf("error = %v, want RejectedError", err)
	}
	if v.Fingerprint != "" {
		t.Error("rejected query has a fingerprint")
	}
}

func TestOtherOrganizationCannotQuery(t *testing.T) {
	_, _, err := executor(nil).Execute(context.Background(), orgB, readerID, `SELECT 1`, nil)
	if !errors.Is(err, connections.ErrNotFound) {
		t.Fatalf("error = %v, want connections.ErrNotFound", err)
	}
}

func TestExplain(t *testing.T) {
	res, v, err := executor(nil).Execute(context.Background(), orgA, readerID, `EXPLAIN SELECT * FROM orders WHERE id = $1`, []any{1.0})
	if err != nil {
		t.Fatal(err)
	}
	if !v.Explain || len(res.Columns) != 1 || res.Columns[0] != "QUERY PLAN" || res.RowCount == 0 {
		t.Fatalf("explain result = %+v", res)
	}
	if _, _, err := executor(nil).Execute(context.Background(), orgA, readerID, `EXPLAIN ANALYZE SELECT 1`, nil); err == nil {
		t.Error("EXPLAIN ANALYZE was accepted")
	}
}
