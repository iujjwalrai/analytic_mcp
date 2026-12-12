//go:build integration

// Package integration runs the real analytic-mcp binary against throwaway Postgres
// containers and drives it the way operators and agents do: the admin CLI, the
// management API over HTTP, and MCP over Streamable HTTP and stdio.
package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"analytic_mcp/internal/testutil/pgtest"
)

var (
	binary  string // path of the built analytic-mcp binary
	env     *pgtest.Env
	baseEnv []string // AMCP_* settings shared by every command
	baseURL string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "amcp-e2e")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	binary = filepath.Join(dir, "analytic-mcp")
	build := exec.Command("go", "build", "-o", binary, "../../cmd/analytic-mcp")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		panic(fmt.Sprintf("building binary: %v", err))
	}

	if env, err = pgtest.Start(ctx); err != nil {
		panic(err)
	}
	defer func() { _ = env.Terminate(ctx) }()

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	addr := freeAddr()
	baseURL = "http://" + addr
	baseEnv = []string{
		"AMCP_PLATFORM_DSN=" + env.PlatformDSN(),
		"AMCP_ENCRYPTION_KEY=" + base64.StdEncoding.EncodeToString(key),
		"AMCP_ALLOW_LOOPBACK=true", // the test databases listen on 127.0.0.1
		"AMCP_HTTP_ADDR=" + addr,
		"AMCP_LOG_LEVEL=warn",
		"PATH=" + os.Getenv("PATH"),
	}

	serve := exec.Command(binary, "serve")
	serve.Env = baseEnv
	var logs bytes.Buffer
	serve.Stderr = &logs
	if err := serve.Start(); err != nil {
		panic(err)
	}
	defer func() {
		_ = serve.Process.Signal(os.Interrupt)
		_ = serve.Wait() // graceful shutdown; exit status checked by TestGracefulShutdown-style runs is not needed here
	}()
	if err := waitReady(30 * time.Second); err != nil {
		panic(fmt.Sprintf("%v\nserver logs:\n%s", err, logs.String()))
	}
	code := m.Run()
	if code != 0 {
		fmt.Fprintf(os.Stderr, "server logs:\n%s\n", logs.String())
	}
	return code
}

func freeAddr() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func waitReady(limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("server not ready after %s", limit)
}

// createOrg runs the admin CLI and returns the organization's admin key.
func createOrg(t *testing.T, name string) string {
	t.Helper()
	cmd := exec.Command(binary, "admin", "create-org", "--name", name)
	cmd.Env = baseEnv
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("create-org: %v", err)
	}
	m := regexp.MustCompile(`admin_key: (amcp_admin_\S+)`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("no admin key in output:\n%s", out)
	}
	return string(m[1])
}

// api calls the management API and decodes the JSON response into out (if non-nil).
func api(t *testing.T, key, method, path string, body any, out any) int {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, baseURL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s %s: decoding %s: %v", method, path, raw, err)
		}
	}
	return resp.StatusCode
}

type apiError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func registerShop(t *testing.T, adminKey, name, host string, port int) string {
	t.Helper()
	var conn struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Password string `json:"password"`
	}
	status := api(t, adminKey, http.MethodPost, "/api/v1/connections", map[string]any{
		"name": name, "host": host, "port": port, "database": pgtest.ShopDatabase,
		"username": pgtest.ReaderUser, "password": pgtest.ReaderPassword, "ssl_mode": "disable",
	}, &conn)
	if status != http.StatusCreated || conn.ID == "" || conn.Status != "active" || conn.Password != "" {
		t.Fatalf("register: %d %+v", status, conn)
	}
	return conn.ID
}

func createKey(t *testing.T, adminKey string, body map[string]any) (id, key string) {
	t.Helper()
	var cred struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	if status := api(t, adminKey, http.MethodPost, "/api/v1/credentials", body, &cred); status != http.StatusCreated || cred.Key == "" {
		t.Fatalf("create credential: %d %+v", status, cred)
	}
	return cred.ID, cred.Key
}

type bearer struct {
	key  string
	next http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return b.next.RoundTrip(r)
}

func connectHTTP(t *testing.T, key string) (*mcp.ClientSession, error) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	s, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   baseURL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{key, http.DefaultTransport}},
		MaxRetries: -1,
	}, nil)
	if err == nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return s, err
}

// call runs a tool and decodes its structured output, or returns the error envelope.
func call(t *testing.T, s *mcp.ClientSession, name string, args map[string]any, out any) *apiError {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		var e apiError
		if err := json.Unmarshal([]byte(text), &e); err != nil {
			t.Fatalf("%s: error content %q is not an envelope", name, text)
		}
		return &e
	}
	if out != nil {
		if err := json.Unmarshal([]byte(text), out); err != nil {
			t.Fatalf("%s: decoding %s: %v", name, text, err)
		}
	}
	return nil
}

const novemberTop5 = `
	SELECT p.name, sum(oi.quantity * oi.unit_price) AS revenue
	FROM orders o
	JOIN order_items oi ON oi.order_id = o.id
	JOIN products p ON p.id = oi.product_id
	WHERE o.status = 'completed' AND o.ordered_at >= '2026-11-01' AND o.ordered_at < '2026-12-01'
	GROUP BY p.name ORDER BY revenue DESC LIMIT 5`

type queryResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	Truncated bool     `json:"truncated"`
}

// TestAgentJourney is the spec's acceptance flow: an operator registers a database
// and issues a key, and an agent discovers the schema and answers a revenue question.
func TestAgentJourney(t *testing.T) {
	admin := createOrg(t, "Acme")
	connID := registerShop(t, admin, "shop", env.Host, env.Port)
	credID, key := createKey(t, admin, map[string]any{"name": "claude"})

	s, err := connectHTTP(t, key)
	if err != nil {
		t.Fatal(err)
	}

	var conns struct {
		Connections []struct{ ID, Name, Engine, Database string } `json:"connections"`
	}
	if e := call(t, s, "list_connections", nil, &conns); e != nil || len(conns.Connections) != 1 || conns.Connections[0].ID != connID {
		t.Fatalf("list_connections: %+v %+v", e, conns)
	}

	var tables struct {
		Tables []struct{ Schema, Name, Kind string } `json:"tables"`
	}
	if e := call(t, s, "list_tables", map[string]any{"connection_id": connID}, &tables); e != nil {
		t.Fatalf("list_tables: %+v", e)
	}
	var names []string
	for _, tb := range tables.Tables {
		names = append(names, tb.Name)
	}
	for _, want := range []string{"customers", "orders", "order_items", "products"} {
		if !slices.Contains(names, want) {
			t.Errorf("list_tables missing %s: %v", want, names)
		}
	}

	var orders struct {
		Columns []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"columns"`
		PrimaryKey []string `json:"primary_key"`
	}
	if e := call(t, s, "describe_table", map[string]any{"connection_id": connID, "table": "orders"}, &orders); e != nil {
		t.Fatalf("describe_table: %+v", e)
	}
	if len(orders.Columns) == 0 || !slices.Equal(orders.PrimaryKey, []string{"id"}) {
		t.Errorf("describe_table orders = %+v", orders)
	}

	var rels struct {
		Relationships []json.RawMessage `json:"relationships"`
	}
	if e := call(t, s, "get_relationships", map[string]any{"connection_id": connID}, &rels); e != nil || len(rels.Relationships) == 0 {
		t.Errorf("get_relationships: %+v %d", e, len(rels.Relationships))
	}

	var res queryResult
	if e := call(t, s, "execute_sql", map[string]any{"connection_id": connID, "query": novemberTop5}, &res); e != nil {
		t.Fatalf("execute_sql: %+v", e)
	}
	if strings.Join(res.Columns, ",") != "name,revenue" || res.RowCount != 5 || res.Truncated {
		t.Fatalf("result = %+v", res)
	}
	if first, _ := json.Marshal(res.Rows[0]); string(first) != `["Laptop Pro 14","61459.00"]` {
		t.Errorf("top product = %s", first)
	}

	t.Run("hostile and broken sql is refused with a stable code", func(t *testing.T) {
		for sql, code := range map[string]string{
			"DELETE FROM orders":                                         "query_rejected",
			"SELECT 1; DROP TABLE orders":                                "query_rejected",
			"SELECT pg_sleep(10)":                                        "query_rejected",
			"SELECT * FROM pg_catalog.pg_authid":                         "query_rejected",
			"WITH d AS (DELETE FROM orders RETURNING *) SELECT * FROM d": "query_rejected",
			"SELECT no_such_column FROM orders":                          "database_error",
		} {
			e := call(t, s, "execute_sql", map[string]any{"connection_id": connID, "query": sql}, nil)
			if e == nil || e.Error.Code != code {
				t.Errorf("%q: got %+v, want %s", sql, e, code)
			}
		}
		var n struct{ Rows [][]any }
		if e := call(t, s, "execute_sql", map[string]any{"connection_id": connID, "query": "SELECT count(*) FROM orders"}, &n); e != nil || n.Rows[0][0] == float64(0) {
			t.Errorf("orders were changed or unreadable: %+v %+v", e, n)
		}
	})

	t.Run("audit trail records each call without data", func(t *testing.T) {
		var out struct {
			Events []struct {
				EventType        string `json:"event_type"`
				Status           string `json:"status"`
				ConnectionID     string `json:"connection_id"`
				ActorType        string `json:"actor_type"`
				ActorID          string `json:"actor_id"`
				QueryFingerprint string `json:"query_fingerprint"`
				ErrorCode        string `json:"error_code"`
			} `json:"audit_events"`
		}
		if status := api(t, admin, http.MethodGet, "/api/v1/audit-events?limit=500", nil, &out); status != 200 {
			t.Fatalf("audit-events: %d", status)
		}
		seen := map[string]bool{}
		for _, e := range out.Events {
			seen[e.EventType+"/"+e.Status] = true
			if e.EventType == "tool.execute_sql" && e.Status == "success" {
				if e.QueryFingerprint == "" || e.ConnectionID != connID || e.ActorType != "agent" || e.ActorID != credID {
					t.Errorf("execute_sql event = %+v", e)
				}
			}
		}
		for _, want := range []string{
			"connection.register/success", "credential.create/success", "tool.list_connections/success",
			"tool.describe_table/success", "tool.execute_sql/success", "tool.execute_sql/rejected", "tool.execute_sql/error",
		} {
			if !seen[want] {
				t.Errorf("no %s audit event; saw %v", want, seen)
			}
		}
		raw, _ := json.Marshal(out)
		if strings.Contains(string(raw), "Laptop Pro") || strings.Contains(string(raw), "61459") {
			t.Error("audit events contain result data")
		}
	})

	t.Run("revoked key stops working at once", func(t *testing.T) {
		if status := api(t, admin, http.MethodDelete, "/api/v1/credentials/"+credID, nil, nil); status != http.StatusNoContent {
			t.Fatalf("revoke: %d", status)
		}
		if _, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_connections"}); err == nil {
			t.Error("revoked key still accepted on an open session")
		}
		if _, err := connectHTTP(t, key); err == nil {
			t.Error("revoked key could start a new session")
		}
	})
}

func TestTenantIsolation(t *testing.T) {
	adminA, adminB := createOrg(t, "tenant-a"), createOrg(t, "tenant-b")
	connA := registerShop(t, adminA, "shop", env.Host, env.Port)
	_, keyB := createKey(t, adminB, map[string]any{"name": "b"})

	s, err := connectHTTP(t, keyB)
	if err != nil {
		t.Fatal(err)
	}
	var conns struct{ Connections []json.RawMessage }
	if e := call(t, s, "list_connections", nil, &conns); e != nil || len(conns.Connections) != 0 {
		t.Errorf("org B sees connections: %+v %+v", e, conns)
	}
	for _, tool := range []string{"list_schemas", "list_tables", "get_relationships"} {
		if e := call(t, s, tool, map[string]any{"connection_id": connA}, nil); e == nil || e.Error.Code != "connection_not_found" {
			t.Errorf("%s on org A's connection: %+v", tool, e)
		}
	}
	if e := call(t, s, "execute_sql", map[string]any{"connection_id": connA, "query": "SELECT 1"}, nil); e == nil || e.Error.Code != "connection_not_found" {
		t.Errorf("execute_sql on org A's connection: %+v", e)
	}

	var apiErr apiError
	if status := api(t, adminB, http.MethodGet, "/api/v1/connections/"+connA, nil, &apiErr); status != 404 || apiErr.Error.Code != "connection_not_found" {
		t.Errorf("org B admin reading org A's connection: %d %+v", status, apiErr)
	}
	if status := api(t, adminB, http.MethodDelete, "/api/v1/connections/"+connA, nil, nil); status != 404 {
		t.Errorf("org B admin revoking org A's connection: %d", status)
	}
	if status := api(t, adminB, http.MethodPost, "/api/v1/credentials", map[string]any{"name": "x", "connection_id": connA}, &apiErr); status != 404 {
		t.Errorf("org B pinning a key to org A's connection: %d", status)
	}
}

func TestPinnedKeyAndScopes(t *testing.T) {
	admin := createOrg(t, "pinned")
	shop := registerShop(t, admin, "shop", env.Host, env.Port)
	other := registerShop(t, admin, "shop-2", env.Host, env.Port)
	_, pinned := createKey(t, admin, map[string]any{"name": "pinned", "connection_id": shop})
	_, readOnly := createKey(t, admin, map[string]any{"name": "schema-only", "scopes": []string{"schema:read"}})

	s, err := connectHTTP(t, pinned)
	if err != nil {
		t.Fatal(err)
	}
	var conns struct {
		Connections []struct{ ID string } `json:"connections"`
	}
	if e := call(t, s, "list_connections", nil, &conns); e != nil || len(conns.Connections) != 1 || conns.Connections[0].ID != shop {
		t.Errorf("pinned list_connections: %+v %+v", e, conns)
	}
	var res queryResult
	if e := call(t, s, "execute_sql", map[string]any{"query": "SELECT 1 AS one"}, &res); e != nil || res.RowCount != 1 {
		t.Errorf("pinned execute_sql without connection_id: %+v %+v", e, res)
	}
	if e := call(t, s, "list_tables", map[string]any{"connection_id": other}, nil); e == nil || e.Error.Code != "connection_not_found" {
		t.Errorf("pinned key on another connection: %+v", e)
	}

	r, err := connectHTTP(t, readOnly)
	if err != nil {
		t.Fatal(err)
	}
	if e := call(t, r, "execute_sql", map[string]any{"connection_id": shop, "query": "SELECT 1"}, nil); e == nil || e.Error.Code != "forbidden" {
		t.Errorf("schema-only key running sql: %+v", e)
	}
	if e := call(t, r, "list_schemas", map[string]any{"connection_id": shop}, nil); e != nil {
		t.Errorf("schema-only key listing schemas: %+v", e)
	}
}

func TestRevokedConnection(t *testing.T) {
	admin := createOrg(t, "revoke-conn")
	conn := registerShop(t, admin, "shop", env.Host, env.Port)
	_, key := createKey(t, admin, map[string]any{"name": "k"})
	s, err := connectHTTP(t, key)
	if err != nil {
		t.Fatal(err)
	}
	if e := call(t, s, "list_tables", map[string]any{"connection_id": conn}, nil); e != nil {
		t.Fatalf("before revoke: %+v", e)
	}
	if status := api(t, admin, http.MethodDelete, "/api/v1/connections/"+conn, nil, nil); status != http.StatusNoContent {
		t.Fatalf("revoke connection: %d", status)
	}
	for _, tool := range []string{"list_tables", "list_schemas"} {
		if e := call(t, s, tool, map[string]any{"connection_id": conn}, nil); e == nil || e.Error.Code != "connection_not_found" {
			t.Errorf("%s after revoke (cached schema must not be served): %+v", tool, e)
		}
	}
}

func TestManagementAPIErrors(t *testing.T) {
	admin := createOrg(t, "api-errors")
	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{"missing fields", map[string]any{"name": "x"}, 400, "validation_failed"},
		{"metadata address", map[string]any{"name": "x", "host": "169.254.169.254", "port": 5432, "database": "d", "username": "u", "password": "p"}, 422, "destination_blocked"},
		{"wrong password", map[string]any{"name": "x", "host": env.Host, "port": env.Port, "database": pgtest.ShopDatabase, "username": pgtest.ReaderUser, "password": "wrong", "ssl_mode": "disable"}, 422, "database_auth_failed"},
		{"nothing listening", map[string]any{"name": "x", "host": "127.0.0.1", "port": 1, "database": "d", "username": "u", "password": "p", "ssl_mode": "disable"}, 422, "database_unreachable"},
	}
	for _, tc := range cases {
		var e apiError
		if status := api(t, admin, http.MethodPost, "/api/v1/connections", tc.body, &e); status != tc.status || e.Error.Code != tc.code {
			t.Errorf("%s: %d %+v, want %d %s", tc.name, status, e, tc.status, tc.code)
		}
		if strings.Contains(e.Error.Message, "wrong") || strings.Contains(e.Error.Message, "SQLSTATE") {
			t.Errorf("%s: message leaks detail: %q", tc.name, e.Error.Message)
		}
	}
	registerShop(t, admin, "dup", env.Host, env.Port)
	var e apiError
	body := map[string]any{"name": "dup", "host": env.Host, "port": env.Port, "database": pgtest.ShopDatabase, "username": pgtest.ReaderUser, "password": pgtest.ReaderPassword, "ssl_mode": "disable"}
	if status := api(t, admin, http.MethodPost, "/api/v1/connections", body, &e); status != 409 || e.Error.Code != "duplicate_name" {
		t.Errorf("duplicate: %d %+v", status, e)
	}
	var list struct{ Connections []json.RawMessage }
	api(t, admin, http.MethodGet, "/api/v1/connections", nil, &list)
	if len(list.Connections) != 1 {
		t.Errorf("failed registrations were saved: %d connections", len(list.Connections))
	}
}

func TestMalformedMCPRequests(t *testing.T) {
	admin := createOrg(t, "malformed")
	_, key := createKey(t, admin, map[string]any{"name": "k"})
	post := func(body []byte) int {
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if status := post([]byte("{not json")); status < 400 || status >= 500 {
		t.Errorf("invalid JSON: status %d, want 4xx", status)
	}
	big := append([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"execute_sql","arguments":{"query":"`),
		bytes.Repeat([]byte("x"), 2<<20)...)
	if status := post(append(big, []byte(`"}}}`)...)); status < 400 || status >= 500 {
		t.Errorf("2 MiB body: status %d, want 4xx", status)
	}
	if resp, err := http.Get(baseURL + "/readyz"); err != nil || resp.StatusCode != 200 {
		t.Errorf("server unhealthy after malformed requests: %v", err)
	}
}

// TestCustomerDatabaseGoesDown registers a second Postgres, stops it, and checks that
// the agent gets a clean error while the server keeps serving other connections.
func TestCustomerDatabaseGoesDown(t *testing.T) {
	ctx := context.Background()
	flaky, err := pgtest.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admin := createOrg(t, "flaky")
	flakyConn := registerShop(t, admin, "flaky", flaky.Host, flaky.Port)
	healthy := registerShop(t, admin, "healthy", env.Host, env.Port)
	_, key := createKey(t, admin, map[string]any{"name": "k"})
	s, err := connectHTTP(t, key)
	if err != nil {
		t.Fatal(err)
	}
	if e := call(t, s, "execute_sql", map[string]any{"connection_id": flakyConn, "query": "SELECT 1"}, nil); e != nil {
		t.Fatalf("before outage: %+v", e)
	}
	if err := flaky.Terminate(ctx); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	e := call(t, s, "execute_sql", map[string]any{"connection_id": flakyConn, "query": "SELECT 1"}, nil)
	if e == nil || (e.Error.Code != "database_unavailable" && e.Error.Code != "database_unreachable") {
		t.Errorf("during outage: %+v, want database_unavailable", e)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("outage error took %s", d)
	}
	if e != nil && (strings.Contains(e.Error.Message, "127.0.0.1") || strings.Contains(e.Error.Message, "dial")) {
		t.Errorf("error leaks network detail: %q", e.Error.Message)
	}
	if e := call(t, s, "execute_sql", map[string]any{"connection_id": healthy, "query": "SELECT 1"}, nil); e != nil {
		t.Errorf("healthy connection affected by the outage: %+v", e)
	}
}

func TestStdioTransport(t *testing.T) {
	admin := createOrg(t, "stdio")
	conn := registerShop(t, admin, "shop", env.Host, env.Port)
	credID, key := createKey(t, admin, map[string]any{"name": "local", "connection_id": conn})

	cmd := exec.Command(binary, "mcp-stdio")
	cmd.Env = append(slices.Clone(baseEnv), "AMCP_AGENT_KEY="+key)
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e-stdio", Version: "1"}, nil)
	s, err := client.Connect(context.Background(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	var res queryResult
	if e := call(t, s, "execute_sql", map[string]any{"query": novemberTop5}, &res); e != nil || res.RowCount != 5 {
		t.Fatalf("stdio execute_sql: %+v %+v", e, res)
	}

	if status := api(t, admin, http.MethodDelete, "/api/v1/credentials/"+credID, nil, nil); status != http.StatusNoContent {
		t.Fatalf("revoke: %d", status)
	}
	if e := call(t, s, "list_connections", nil, nil); e == nil || e.Error.Code != "unauthorized" {
		t.Errorf("stdio after revoke: %+v, want unauthorized", e)
	}

	bad := exec.Command(binary, "mcp-stdio")
	bad.Env = append(slices.Clone(baseEnv), "AMCP_AGENT_KEY=amcp_agent_nope")
	if out, err := bad.CombinedOutput(); err == nil || !strings.Contains(string(out), "invalid or expired") {
		t.Errorf("stdio with a bad key: err %v output %s", err, out)
	}
}
