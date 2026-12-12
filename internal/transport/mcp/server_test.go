package mcptransport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // driver for the unreachable audit database below
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"analytic_mcp/internal/audit"
	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/ratelimit"
)

const (
	fullKey   = "amcp_agent_full"
	readKey   = "amcp_agent_read"
	pinnedKey = "amcp_agent_pinned"
	pinnedTo  = "11111111-1111-4111-8111-111111111111"
	otherConn = "22222222-2222-4222-8222-222222222222"
	brokenKey = "amcp_agent_broken" // the key lookup itself fails
)

func fakeAuthenticate(_ context.Context, key string) (auth.Principal, error) {
	base := auth.Principal{Kind: auth.KindAgent, OrganizationID: "org", ExpiresAt: time.Now().Add(time.Hour)}
	switch key {
	case fullKey:
		base.CredentialID, base.Scopes = "full", auth.AllScopes
	case readKey:
		base.CredentialID, base.Scopes = "read", []string{auth.ScopeSchemaRead}
	case pinnedKey:
		base.CredentialID, base.Scopes, base.ConnectionID = "pinned", auth.AllScopes, pinnedTo
	case brokenKey:
		return auth.Principal{}, errors.New("dial tcp 10.0.0.5:5432: password=hunter2 refused")
	default:
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	return base, nil
}

// testServer serves the MCP handler with no backing services: every case here is
// decided before a service is called. Audit writes go to an unreachable database,
// which also proves a failed audit write does not fail the call.
func testServer(t *testing.T, limiter *ratelimit.Limiter) *httptest.Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	auditDB, err := sql.Open("pgx", "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = auditDB.Close() })
	server := NewServer(Deps{Audit: audit.NewRecorder(auditDB, logger), Logger: logger, Version: "test"}, PrincipalFromTokenInfo)
	if limiter == nil {
		limiter = ratelimit.New(6000, 1000)
	}
	srv := httptest.NewServer(NewHTTPHandler(server, fakeAuthenticate, limiter, logger))
	t.Cleanup(srv.Close)
	return srv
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

func connect(t *testing.T, url, key string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   url,
		HTTPClient: &http.Client{Transport: bearer{key, http.DefaultTransport}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// toolErr calls a tool that must fail and returns its error envelope.
func toolErr(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (code, message string) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error %v, want a tool error", name, err)
	}
	if !res.IsError || len(res.Content) != 1 {
		t.Fatalf("%s: result %+v, want one error content", name, res)
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s: content %T, want text", name, res.Content[0])
	}
	var env struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal([]byte(text.Text), &env); err != nil {
		t.Fatalf("%s: error content %q is not the JSON envelope: %v", name, text.Text, err)
	}
	return env.Error.Code, env.Error.Message
}

func TestMissingOrInvalidKeyIsRejected(t *testing.T) {
	srv := testServer(t, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for name, header := range map[string]string{
		"no header":      "",
		"unknown key":    "Bearer amcp_agent_nope",
		"basic auth":     "Basic dXNlcjpwYXNz",
		"bearer, no key": "Bearer ",
	} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, resp.StatusCode)
		}
		if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: WWW-Authenticate = %q", name, resp.Header.Get("WWW-Authenticate"))
		}
	}
}

func TestToolsAreListedReadOnly(t *testing.T) {
	s := connect(t, testServer(t, nil).URL, fullKey)
	res, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s is not annotated read-only", tool.Name)
		}
		if tool.Description == "" {
			t.Errorf("%s has no description", tool.Name)
		}
	}
	slices.Sort(names)
	want := []string{"describe_table", "execute_sql", "get_relationships", "list_connections", "list_schemas", "list_tables"}
	if !slices.Equal(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}
	for _, tool := range res.Tools {
		if tool.Name != "execute_sql" {
			continue
		}
		schema, _ := json.Marshal(tool.InputSchema)
		if !strings.Contains(string(schema), `"required":["query"]`) {
			t.Errorf("execute_sql input schema %s does not require query", schema)
		}
	}
	if !strings.Contains(s.InitializeResult().Instructions, "untrusted") {
		t.Error("server instructions do not warn that database content is untrusted")
	}
}

func TestMissingScopeIsForbidden(t *testing.T) {
	s := connect(t, testServer(t, nil).URL, readKey)
	code, msg := toolErr(t, s, "execute_sql", map[string]any{"connection_id": otherConn, "query": "SELECT 1"})
	if code != "forbidden" || !strings.Contains(msg, "query:execute") {
		t.Errorf("got %s: %s, want forbidden for query:execute", code, msg)
	}
}

func TestPinnedKeyCannotUseAnotherConnection(t *testing.T) {
	s := connect(t, testServer(t, nil).URL, pinnedKey)
	for _, tool := range []string{"list_schemas", "list_tables", "get_relationships"} {
		if code, _ := toolErr(t, s, tool, map[string]any{"connection_id": otherConn}); code != "connection_not_found" {
			t.Errorf("%s: code %s, want connection_not_found", tool, code)
		}
	}
	if code, _ := toolErr(t, s, "describe_table", map[string]any{"connection_id": otherConn, "table": "orders"}); code != "connection_not_found" {
		t.Errorf("describe_table: code %s, want connection_not_found", code)
	}
	if code, _ := toolErr(t, s, "execute_sql", map[string]any{"connection_id": otherConn, "query": "SELECT 1"}); code != "connection_not_found" {
		t.Errorf("execute_sql: code %s, want connection_not_found", code)
	}
}

func TestUnpinnedKeyMustNameAConnection(t *testing.T) {
	s := connect(t, testServer(t, nil).URL, fullKey)
	code, msg := toolErr(t, s, "list_tables", map[string]any{})
	if code != "validation_failed" || !strings.Contains(msg, "connection_id") {
		t.Errorf("got %s: %s, want validation_failed on connection_id", code, msg)
	}
}

func TestInvalidArgumentsAreRejectedBeforeTheHandler(t *testing.T) {
	s := connect(t, testServer(t, nil).URL, fullKey)
	for name, args := range map[string]map[string]any{
		"missing query":  {"connection_id": otherConn},
		"query not text": {"connection_id": otherConn, "query": 42},
		"unknown field":  {"connection_id": otherConn, "query": "SELECT 1", "sql": "DROP TABLE x"},
	} {
		res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "execute_sql", Arguments: args})
		if err == nil && (res == nil || !res.IsError) {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	if _, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "drop_database"}); err == nil {
		t.Error("unknown tool accepted")
	}
}

func TestRateLimitPerKey(t *testing.T) {
	srv := testServer(t, ratelimit.New(1, 2))
	post := func(key string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	for i := range 2 {
		if resp := post(fullKey); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i+1, resp.StatusCode)
		}
	}
	resp := post(fullKey)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Errorf("over the limit: status %d Retry-After %q, want 429 with Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if resp := post(readKey); resp.StatusCode != http.StatusOK {
		t.Errorf("another key: status %d, want 200", resp.StatusCode)
	}
}

func TestKeyLookupFailureDoesNotLeakDetail(t *testing.T) {
	srv := testServer(t, nil)
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+brokenKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", resp.StatusCode)
	}
	if string(body) != `{"error":{"code":"internal_error","message":"internal error"}}`+"\n" {
		t.Errorf("body = %s, want the generic error envelope", body)
	}
}
