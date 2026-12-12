package query

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateAccepts(t *testing.T) {
	cases := map[string]string{
		"simple select":      `SELECT COUNT(*) FROM orders`,
		"trailing semicolon": `SELECT 1;`,
		"leading comment":    "-- top products\nSELECT name FROM products",
		"join + group + order": `SELECT p.name, sum(oi.quantity * oi.unit_price) AS revenue
			FROM orders o JOIN order_items oi ON oi.order_id = o.id JOIN products p ON p.id = oi.product_id
			WHERE o.status = 'completed' AND o.ordered_at >= '2026-11-01' AND o.ordered_at < '2026-12-01'
			GROUP BY p.name ORDER BY revenue DESC LIMIT 5`,
		"read-only CTE":         `WITH x AS (SELECT id FROM orders) SELECT count(*) FROM x`,
		"recursive CTE":         `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 5) SELECT * FROM n`,
		"union":                 `SELECT id FROM orders UNION SELECT id FROM payments`,
		"values":                `VALUES (1, 'a'), (2, 'b')`,
		"subquery in where":     `SELECT * FROM customers WHERE id IN (SELECT customer_id FROM orders)`,
		"lateral":               `SELECT * FROM customers c, LATERAL (SELECT * FROM orders o WHERE o.customer_id = c.id LIMIT 1) x`,
		"window function":       `SELECT id, rank() OVER (ORDER BY ordered_at) FROM orders`,
		"bind parameter":        `SELECT * FROM orders WHERE customer_id = $1 AND status = $2`,
		"schema-qualified user": `SELECT * FROM public.orders`,
		"safe functions":        `SELECT lower(name), date_trunc('month', now()), pg_typeof(1), coalesce(null, 1) FROM products`,
		"qualified safe func":   `SELECT pg_catalog.count(*) FROM orders`,
		"word pg_ in a string":  `SELECT 'pg_sleep(10)' AS text`,
		"explain":               `EXPLAIN SELECT * FROM orders`,
		"explain with options":  `EXPLAIN (FORMAT JSON, COSTS true) SELECT * FROM orders`,
	}
	for name, sql := range cases {
		t.Run(name, func(t *testing.T) {
			v, err := Validate(sql)
			if err != nil {
				t.Fatalf("Validate(%q) = %v, want accepted", sql, err)
			}
			if v.Fingerprint == "" {
				t.Error("empty fingerprint")
			}
			if v.Explain != strings.HasPrefix(sql, "EXPLAIN") {
				t.Errorf("Explain = %v", v.Explain)
			}
		})
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]struct {
		sql    string
		reason string // substring of the rejection reason
	}{
		// Spec §11: destructive statements.
		"drop":   {`DROP TABLE users`, "only SELECT statements are allowed, got DROP"},
		"delete": {`DELETE FROM orders`, "got DELETE"},
		"update": {`UPDATE users SET role = 'admin'`, "got UPDATE"},
		"insert": {`INSERT INTO users VALUES (1, 'x')`, "got INSERT"},

		// Spec §11: multiple statements, including a smuggled write.
		"two selects":           {`SELECT 1; SELECT 2`, "exactly one statement"},
		"select then drop":      {`SELECT 1; DROP TABLE users`, "exactly one statement"},
		"comment hides nothing": {"SELECT 1; -- harmless\nDELETE FROM orders", "exactly one statement"},

		// Other statement types.
		"truncate":     {`TRUNCATE orders`, "got TRUNCATE"},
		"alter":        {`ALTER TABLE orders ADD COLUMN x int`, "got ALTER"},
		"create":       {`CREATE TABLE x (id int)`, "got CREATE"},
		"grant":        {`GRANT ALL ON orders TO public`, "got GRANT"},
		"copy":         {`COPY orders TO '/tmp/x'`, "got COPY"},
		"set":          {`SET statement_timeout = 0`, "got VARIABLESET"},
		"reset role":   {`RESET ROLE`, "only SELECT"},
		"begin":        {`BEGIN`, "only SELECT"},
		"commit":       {`COMMIT`, "only SELECT"},
		"do block":     {`DO $$ BEGIN DELETE FROM orders; END $$`, "got DO"},
		"call":         {`CALL do_something()`, "got CALL"},
		"prepare":      {`PREPARE p AS SELECT 1`, "got PREPARE"},
		"execute":      {`EXECUTE p`, "got EXECUTE"},
		"listen":       {`LISTEN chan`, "got LISTEN"},
		"vacuum":       {`VACUUM orders`, "got VACUUM"},
		"merge":        {`MERGE INTO orders USING x ON true WHEN MATCHED THEN DELETE`, "got MERGE"},
		"lock":         {`LOCK TABLE orders`, "got LOCK"},
		"declare":      {`DECLARE c CURSOR FOR SELECT 1`, "got DECLARECURSOR"},
		"empty":        {``, "query is empty"},
		"only spaces":  {"   \n\t", "query is empty"},
		"only comment": {`-- nothing`, "exactly one statement is allowed, got 0"},
		"syntax error": {`SELEC 1`, "syntax error"},
		"unterminated": {`SELECT 'abc`, "syntax error"},

		// SELECT forms that write or lock.
		"select into":           {`SELECT * INTO new_table FROM orders`, "SELECT INTO"},
		"for update":            {`SELECT * FROM orders FOR UPDATE`, "row locking"},
		"for share in subquery": {`SELECT * FROM (SELECT * FROM orders FOR SHARE) x`, "row locking"},
		"writable cte delete":   {`WITH d AS (DELETE FROM orders RETURNING *) SELECT * FROM d`, "data-modifying CTE"},
		"writable cte insert":   {`WITH i AS (INSERT INTO t VALUES (1) RETURNING *) SELECT 1`, "data-modifying CTE"},
		"nested writable cte":   {`SELECT * FROM (WITH u AS (UPDATE t SET a = 1 RETURNING *) SELECT * FROM u) x`, "data-modifying CTE"},

		// EXPLAIN.
		"explain analyze":         {`EXPLAIN ANALYZE SELECT * FROM orders`, "EXPLAIN ANALYZE"},
		"explain (analyze)":       {`EXPLAIN (ANALYZE, BUFFERS) SELECT 1`, "EXPLAIN ANALYZE"},
		"explain (analyze false)": {`EXPLAIN (ANALYZE false) SELECT 1`, "EXPLAIN ANALYZE"},
		"explain delete":          {`EXPLAIN DELETE FROM orders`, "EXPLAIN is only allowed for SELECT"},
		"explain select into":     {`EXPLAIN SELECT * INTO x FROM orders`, "SELECT INTO"},

		// Restricted schemas and system catalogs.
		"pg_catalog table":        {`SELECT * FROM pg_catalog.pg_authid`, `schema "pg_catalog"`},
		"information_schema":      {`SELECT * FROM information_schema.tables`, `schema "information_schema"`},
		"upper-case schema":       {`SELECT * FROM "PG_CATALOG".pg_class`, `not allowed`},
		"unqualified pg_ catalog": {`SELECT usename, passwd FROM pg_shadow`, `system catalog "pg_shadow"`},
		"pg_ catalog in join":     {`SELECT * FROM orders JOIN pg_stat_activity a ON true`, `system catalog`},
		"pg_ catalog in cte":      {`WITH x AS (SELECT * FROM pg_settings) SELECT * FROM x`, `system catalog`},
		"pg_ catalog in subquery": {`SELECT (SELECT count(*) FROM pg_roles)`, `system catalog`},
		"pg_temp":                 {`SELECT * FROM pg_temp.foo`, `not allowed`},

		// Denied functions, anywhere in the tree.
		"pg_sleep":               {`SELECT pg_sleep(10)`, "pg_sleep()"},
		"qualified pg_sleep":     {`SELECT pg_catalog.pg_sleep(10)`, "pg_sleep()"},
		"pg_sleep_for in where":  {`SELECT * FROM orders WHERE pg_sleep_for('1 minute') IS NULL`, "pg_sleep_for()"},
		"read file":              {`SELECT pg_read_file('/etc/passwd')`, "pg_read_file()"},
		"ls dir":                 {`SELECT pg_ls_dir('.')`, "pg_ls_dir()"},
		"large object":           {`SELECT lo_import('/etc/passwd')`, "lo_import()"},
		"dblink":                 {`SELECT * FROM dblink('host=10.0.0.1', 'select 1') AS t(x int)`, "dblink()"},
		"set_config":             {`SELECT set_config('statement_timeout', '0', false)`, "set_config()"},
		"current_setting":        {`SELECT current_setting('data_directory')`, "current_setting()"},
		"terminate backend":      {`SELECT pg_terminate_backend(1)`, "pg_terminate_backend()"},
		"advisory lock":          {`SELECT pg_advisory_lock(1)`, "pg_advisory_lock()"},
		"nextval":                {`SELECT nextval('orders_id_seq')`, "nextval()"},
		"query_to_xml bypass":    {`SELECT query_to_xml('DELETE FROM orders RETURNING 1', true, true, '')`, "query_to_xml()"},
		"upper-case function":    {`SELECT PG_SLEEP(1)`, "pg_sleep()"},
		"quoted function":        {`SELECT "pg_sleep"(1)`, "pg_sleep()"},
		"function in order by":   {`SELECT * FROM orders ORDER BY pg_sleep(1)`, "pg_sleep()"},
		"function in lateral":    {`SELECT * FROM orders, LATERAL pg_sleep(1)`, "pg_sleep()"},
		"function in values":     {`VALUES (pg_sleep(1))`, "pg_sleep()"},
		"function in cte":        {`WITH x AS (SELECT pg_sleep(1)) SELECT * FROM x`, "pg_sleep()"},
		"function in explain":    {`EXPLAIN SELECT pg_sleep(1)`, "pg_sleep()"},
		"function in union arm":  {`SELECT 1 UNION SELECT pg_sleep(1)::int`, "pg_sleep()"},
		"function in case":       {`SELECT CASE WHEN true THEN pg_sleep(1) END`, "pg_sleep()"},
		"function in agg filter": {`SELECT count(*) FILTER (WHERE pg_sleep(1) IS NULL) FROM orders`, "pg_sleep()"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Validate(tc.sql)
			var rej *RejectedError
			if !errors.As(err, &rej) {
				t.Fatalf("Validate(%q) = %v, want RejectedError", tc.sql, err)
			}
			if !strings.Contains(rej.Reason, tc.reason) {
				t.Errorf("reason = %q, want it to contain %q", rej.Reason, tc.reason)
			}
		})
	}
}

func TestValidateRejectsHugeQuery(t *testing.T) {
	sql := "SELECT " + strings.Repeat("1+", MaxQueryLength) + "1"
	var rej *RejectedError
	if _, err := Validate(sql); !errors.As(err, &rej) || !strings.Contains(rej.Reason, "longer than") {
		t.Fatalf("Validate(huge) = %v", err)
	}
}

func TestFingerprintIgnoresLiterals(t *testing.T) {
	a, err := Validate(`SELECT * FROM orders WHERE id = 5`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Validate(`select *  from orders where id = 999`)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Validate(`SELECT * FROM customers WHERE id = 5`)
	if err != nil {
		t.Fatal(err)
	}
	if a.Fingerprint != b.Fingerprint {
		t.Error("same query shape gave different fingerprints")
	}
	if a.Fingerprint == c.Fingerprint {
		t.Error("different tables gave the same fingerprint")
	}
}
