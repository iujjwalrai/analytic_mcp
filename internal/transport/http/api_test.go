package httptransport

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/ratelimit"
)

const adminKey = "amcp_admin_test"

// apiServer serves the router with an API that has no services: every case here is
// decided before a service would be called.
func apiServer(t *testing.T, limiter *ratelimit.Limiter, ready func(context.Context) error) *httptest.Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if limiter == nil {
		limiter = ratelimit.New(6000, 1000)
	}
	api := &API{
		Authenticate: func(_ context.Context, key string) (auth.Principal, error) {
			switch key {
			case adminKey:
				return auth.Principal{Kind: auth.KindAdmin, OrganizationID: "org", CredentialID: "admin"}, nil
			case "amcp_admin_broken":
				return auth.Principal{}, errors.New("pq: connection to 10.0.0.5 failed: password=hunter2")
			}
			return auth.Principal{}, auth.ErrUnauthenticated
		},
		Limiter: limiter,
		Logger:  logger,
	}
	srv := httptest.NewServer(NewRouter(logger, Options{API: api, Ready: ready}))
	t.Cleanup(srv.Close)
	return srv
}

func do(t *testing.T, method, url, key, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, strings.TrimSpace(string(b))
}

func TestAPIRequiresAdminKey(t *testing.T) {
	srv := apiServer(t, nil, nil)
	for name, key := range map[string]string{
		"no key":    "",
		"unknown":   "amcp_admin_nope",
		"agent key": "amcp_agent_whatever",
	} {
		status, h, body := do(t, http.MethodGet, srv.URL+"/api/v1/connections", key, "")
		if status != 401 || body != `{"error":{"code":"unauthorized","message":"invalid or expired API key"}}` {
			t.Errorf("%s: %d %s, want 401 unauthorized envelope", name, status, body)
		}
		if !strings.HasPrefix(h.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: WWW-Authenticate = %q", name, h.Get("WWW-Authenticate"))
		}
	}
}

func TestAPIKeyLookupFailureDoesNotLeak(t *testing.T) {
	status, _, body := do(t, http.MethodGet, apiServer(t, nil, nil).URL+"/api/v1/connections", "amcp_admin_broken", "")
	if status != 500 || body != `{"error":{"code":"internal_error","message":"internal error"}}` {
		t.Errorf("got %d %s, want the generic 500 envelope", status, body)
	}
}

func TestAPIRejectsBadBodies(t *testing.T) {
	srv := apiServer(t, nil, nil)
	cases := []struct {
		name, body, code string
		status           int
	}{
		{"empty", "", "invalid_request", 400},
		{"not json", "{name:", "invalid_request", 400},
		{"wrong type", `{"name":"x","port":"5432"}`, "invalid_request", 400},
		{"unknown field", `{"name":"x","is_admin":true}`, "invalid_request", 400},
		{"two objects", `{"name":"x"}{"name":"y"}`, "invalid_request", 400},
		{"too large", `{"name":"` + strings.Repeat("x", maxBodyBytes) + `"}`, "body_too_large", 413},
	}
	for _, tc := range cases {
		for _, path := range []string{"/api/v1/connections", "/api/v1/credentials"} {
			status, _, body := do(t, http.MethodPost, srv.URL+path, adminKey, tc.body)
			if status != tc.status || !strings.Contains(body, `"code":"`+tc.code+`"`) {
				t.Errorf("%s %s: %d %s, want %d %s", tc.name, path, status, body, tc.status, tc.code)
			}
		}
	}
}

func TestAPIAuditLimitIsValidated(t *testing.T) {
	srv := apiServer(t, nil, nil)
	for _, q := range []string{"0", "501", "abc", "-1"} {
		status, _, body := do(t, http.MethodGet, srv.URL+"/api/v1/audit-events?limit="+q, adminKey, "")
		if status != 400 || !strings.Contains(body, "validation_failed") {
			t.Errorf("limit=%s: %d %s, want 400 validation_failed", q, status, body)
		}
	}
}

func TestAPIRateLimit(t *testing.T) {
	srv := apiServer(t, ratelimit.New(1, 1), nil)
	if status, _, _ := do(t, http.MethodGet, srv.URL+"/api/v1/audit-events?limit=abc", adminKey, ""); status != 400 {
		t.Fatalf("first request: %d, want it to pass the limiter", status)
	}
	status, h, body := do(t, http.MethodGet, srv.URL+"/api/v1/audit-events?limit=abc", adminKey, "")
	if status != 429 || h.Get("Retry-After") == "" || !strings.Contains(body, "rate_limited") {
		t.Errorf("second request: %d %s Retry-After=%q, want 429 rate_limited", status, body, h.Get("Retry-After"))
	}
}

func TestReadiness(t *testing.T) {
	ok := apiServer(t, nil, func(context.Context) error { return nil })
	if status, _, body := do(t, http.MethodGet, ok.URL+"/readyz", "", ""); status != 200 || body != `{"status":"ready"}` {
		t.Errorf("ready: %d %s", status, body)
	}
	down := apiServer(t, nil, func(context.Context) error { return errors.New("connection refused") })
	if status, _, body := do(t, http.MethodGet, down.URL+"/readyz", "", ""); status != 503 || body != `{"status":"unavailable"}` {
		t.Errorf("down: %d %s", status, body)
	}
	if status, _, _ := do(t, http.MethodGet, down.URL+"/healthz", "", ""); status != 200 {
		t.Errorf("healthz should stay 200 when dependencies are down, got %d", status)
	}
}
