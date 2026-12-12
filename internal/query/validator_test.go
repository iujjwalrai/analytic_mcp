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
		"sql-standard syntax": `SELECT extract(month FROM ordered_at), substring(name FROM 1 FOR 3), trim(name),
			position('a' IN name), ordered_at AT TIME ZONE 'UTC', overlay(name PLACING 'x' FROM 1),
			name SIMILAR TO 'a%', (DATE '2026-01-01', DATE '2026-02-01') OVERLAPS (DATE '2026-01-15', DATE '2026-03-01'),
			CURRENT_DATE, CAST(total AS numeric), total::text, coalesce(a, b), nullif(a, b), greatest(a, b)
			FROM orders`,
		"operators": `SELECT a + b * c - d / e % f, a || b, -a, a = b, a <> b, a != b, a IS DISTINCT FROM b,
			name LIKE 'a%', name ILIKE 'a%', name NOT LIKE 'b%', name ~ '^a', name !~* 'b',
			data -> 'k', data ->> 'k', data #>> '{a,b}', data @> '{"a":1}', data ? 'k', tags && ARRAY['x'],
			id IN (1, 2), id NOT IN (3), id BETWEEN 1 AND 5, id = ANY (ARRAY[1, 2]), doc @@ to_tsquery('x')
			FROM orders`,
		"analytics": `SELECT date_trunc('week', ordered_at) AS week, count(DISTINCT customer_id),
			percentile_cont(0.5) WITHIN GROUP (ORDER BY total), string_agg(status, ', ' ORDER BY status),
			sum(total) FILTER (WHERE status = 'completed'),
			lag(sum(total)) OVER (ORDER BY date_trunc('week', ordered_at)),
			round(100.0 * sum(total) / nullif(sum(sum(total)) OVER (), 0), 2), to_char(max(ordered_at), 'YYYY-MM')
			FROM orders GROUP BY 1 ORDER BY 1`,
		"date spine":           `SELECT d::date FROM generate_series(DATE '2026-01-01', DATE '2026-12-01', interval '1 month') AS d`,
		"json functions":       `SELECT jsonb_build_object('n', name), jsonb_array_length(tags) FROM products, jsonb_array_elements(tags) t`,
		"any subquery":         `SELECT * FROM orders WHERE total > ALL (SELECT total FROM orders WHERE status = 'cancelled')`,
		"order by using":       `SELECT * FROM orders ORDER BY total USING >`,
		"tablesample":          `SELECT * FROM orders TABLESAMPLE bernoulli(10)`,
		"cast-style function":  `SELECT date(ordered_at), text(id) FROM orders`,
		"explain":              `EXPLAIN SELECT * FROM orders`,
		"explain with options": `EXPLAIN (FORMAT JSON, COSTS true) SELECT * FROM orders`,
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

		// Functions that run SQL passed as a string: the parser never sees that SQL.
		"ts_stat bypass":    {`SELECT * FROM ts_stat('SELECT pg_sleep(3)::text::tsvector')`, "ts_stat()"},
		"ts_rewrite bypass": {`SELECT ts_rewrite('a'::tsquery, 'SELECT pg_sleep(2)::text::tsquery, ''b''::tsquery')`, "ts_rewrite()"},
		"ts_stat catalog":   {`SELECT word FROM ts_stat('SELECT to_tsvector(''simple'', datname) FROM pg_database')`, "ts_stat()"},
		"cursor_to_xml":     {`SELECT cursor_to_xml('c', 1, true, true, '')`, "cursor_to_xml()"},

		// Anything not on the allowlist, including unknown and customer-defined functions.
		"session activity":     {`SELECT * FROM pg_stat_get_activity(NULL)`, "pg_stat_get_activity()"},
		"server address":       {`SELECT inet_server_addr()`, "inet_server_addr()"},
		"server version":       {`SELECT version()`, "version()"},
		"settings function":    {`SELECT * FROM pg_show_all_settings()`, "pg_show_all_settings()"},
		"other database size":  {`SELECT pg_database_size('postgres')`, "pg_database_size()"},
		"session seed":         {`SELECT setseed(0.5)`, "setseed()"},
		"custom function":      {`SELECT run_report('x')`, "run_report()"},
		"custom aggregate":     {`SELECT my_agg(total) FROM orders`, "my_agg()"},
		"qualified custom":     {`SELECT public.lower(name) FROM products`, "public.lower()"},
		"quoted capitals":      {`SELECT "LOWER"(name) FROM products`, "LOWER()"},
		"three-part name":      {`SELECT shop.pg_catalog.lower(name) FROM products`, "shop.pg_catalog.lower()"},
		"set-returning custom": {`SELECT * FROM evil_rows()`, "evil_rows()"},

		// Operators, which can also be backed by customer-defined functions.
		"custom operator":       {`SELECT a === b FROM orders`, "operator === is not allowed"},
		"qualified operator":    {`SELECT a OPERATOR(public.+) b FROM orders`, "operator public.+ is not allowed"},
		"custom operator any":   {`SELECT * FROM orders WHERE id === ANY (SELECT id FROM orders)`, "operator ==="},
		"custom order by using": {`SELECT * FROM orders ORDER BY id USING ===`, "operator ==="},
		"custom tablesample":    {`SELECT * FROM orders TABLESAMPLE system_time(1000)`, "TABLESAMPLE method system_time"},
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
