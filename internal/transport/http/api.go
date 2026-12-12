package httptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"analytic_mcp/internal/audit"
	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/credentials"
	"analytic_mcp/internal/ratelimit"
	"analytic_mcp/internal/schema"
	"analytic_mcp/internal/transport/apierr"
)

// maxBodyBytes caps every management API request body.
const maxBodyBytes = 64 << 10

// API holds the services behind /api/v1. Handlers only call services.
type API struct {
	Authenticate func(ctx context.Context, key string) (auth.Principal, error) // org admin keys
	Connections  *connections.Service
	Credentials  *credentials.Service
	Schema       *schema.Service
	Audit        *audit.Recorder
	Limiter      *ratelimit.Limiter
	Logger       *slog.Logger
}

func (a *API) routes(r chi.Router) {
	r.Use(a.requireAdmin)
	r.Post("/connections", a.registerConnection)
	r.Get("/connections", a.listConnections)
	r.Get("/connections/{id}", a.getConnection)
	r.Post("/connections/{id}/test", a.testConnection)
	r.Post("/connections/{id}/refresh-schema", a.refreshSchema)
	r.Delete("/connections/{id}", a.revokeConnection)
	r.Post("/credentials", a.createCredential)
	r.Get("/credentials", a.listCredentials)
	r.Delete("/credentials/{id}", a.revokeCredential)
	r.Get("/audit-events", a.listAuditEvents)
}

// requireAdmin authenticates "Authorization: Bearer amcp_admin_..." and rate limits per key.
func (a *API) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="analytic_mcp"`)
			a.fail(w, auth.ErrUnauthenticated)
			return
		}
		p, err := a.Authenticate(r.Context(), strings.TrimSpace(token))
		if err != nil {
			if errors.Is(err, auth.ErrUnauthenticated) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="analytic_mcp", error="invalid_token"`)
			}
			a.fail(w, err)
			return
		}
		if allowed, retry := a.Limiter.Allow("admin:" + p.CredentialID); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
			writeError(w, apierr.New(http.StatusTooManyRequests, "rate_limited", "too many requests for this key; retry later"))
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

// connectionView is the API form of a connection. It never includes the password.
type connectionView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Engine    string    `json:"engine"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	Database  string    `json:"database"`
	Username  string    `json:"username"`
	SSLMode   string    `json:"ssl_mode"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func viewOf(c connections.Connection) connectionView {
	return connectionView{
		ID: c.ID, Name: c.Name, Engine: string(c.Engine), Host: c.Host, Port: c.Port, Database: c.Database,
		Username: c.Username, SSLMode: string(c.SSLMode), Status: string(c.Status), CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
	}
}

type registerRequest struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Database string `json:"database"`
	Username string `json:"username"`
	Password string `json:"password"`
	SSLMode  string `json:"ssl_mode"`
}

func (a *API) registerConnection(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if !a.decode(w, r, &req) {
		return
	}
	var conn connections.Connection
	_, err := a.audited(r, "connection.register", "", func() (string, error) {
		var err error
		conn, err = a.Connections.Register(r.Context(), principal(r).OrganizationID, connections.DatabaseConfig{
			Name: req.Name, Host: req.Host, Port: req.Port, Database: req.Database,
			Username: req.Username, Password: req.Password, SSLMode: connections.SSLMode(req.SSLMode),
		})
		return conn.ID, err
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, viewOf(conn))
}

func (a *API) listConnections(w http.ResponseWriter, r *http.Request) {
	list, err := a.Connections.List(r.Context(), principal(r).OrganizationID)
	if err != nil {
		a.fail(w, err)
		return
	}
	out := make([]connectionView, 0, len(list))
	for _, c := range list {
		out = append(out, viewOf(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{"connections": out})
}

func (a *API) getConnection(w http.ResponseWriter, r *http.Request) {
	c, err := a.Connections.Get(r.Context(), principal(r).OrganizationID, chi.URLParam(r, "id"))
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewOf(c))
}

func (a *API) testConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := a.audited(r, "connection.test", id, func() (string, error) {
		return id, a.Connections.Test(r.Context(), principal(r).OrganizationID, id)
	}); err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) refreshSchema(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := a.audited(r, "connection.refresh_schema", id, func() (string, error) {
		return id, a.Schema.Refresh(r.Context(), principal(r).OrganizationID, id)
	}); err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "refreshed"})
}

func (a *API) revokeConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := a.audited(r, "connection.revoke", id, func() (string, error) {
		if err := a.Connections.Revoke(r.Context(), principal(r).OrganizationID, id); err != nil {
			return id, err
		}
		a.Schema.Forget(id)
		return id, nil
	}); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type createCredentialRequest struct {
	Name          string   `json:"name"`
	ConnectionID  string   `json:"connection_id"`
	Scopes        []string `json:"scopes"`
	ExpiresInDays int      `json:"expires_in_days"`
}

type createCredentialResponse struct {
	credentials.Credential
	Key string `json:"key"`
}

func (a *API) createCredential(w http.ResponseWriter, r *http.Request) {
	var req createCredentialRequest
	if !a.decode(w, r, &req) {
		return
	}
	var (
		cred credentials.Credential
		key  string
	)
	_, err := a.audited(r, "credential.create", req.ConnectionID, func() (string, error) {
		var err error
		cred, key, err = a.Credentials.Create(r.Context(), principal(r).OrganizationID, credentials.CreateInput{
			Name: req.Name, ConnectionID: req.ConnectionID, Scopes: req.Scopes, ExpiresInDays: req.ExpiresInDays,
		})
		return req.ConnectionID, err
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, createCredentialResponse{Credential: cred, Key: key})
}

func (a *API) listCredentials(w http.ResponseWriter, r *http.Request) {
	list, err := a.Credentials.List(r.Context(), principal(r).OrganizationID)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"credentials": list})
}

func (a *API) revokeCredential(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := a.audited(r, "credential.revoke", "", func() (string, error) {
		return "", a.Credentials.Revoke(r.Context(), principal(r).OrganizationID, id)
	}); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listAuditEvents(w http.ResponseWriter, r *http.Request) {
	limit := 0
	if s := r.URL.Query().Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 500 {
			writeError(w, apierr.New(http.StatusBadRequest, "validation_failed", "limit: must be between 1 and 500"))
			return
		}
		limit = n
	}
	events, err := a.Audit.List(r.Context(), principal(r).OrganizationID, limit)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"audit_events": events})
}

// audited runs fn and records one admin audit event with its outcome. fn returns the
// connection id the action touched, if any. A failed audit write is logged by the
// recorder and does not fail the request.
func (a *API) audited(r *http.Request, eventType, connID string, fn func() (string, error)) (string, error) {
	p := principal(r)
	start := time.Now()
	id, err := fn()
	if id == "" {
		id = connID
	}
	ms := time.Since(start).Milliseconds()
	ev := audit.Event{
		OrganizationID: p.OrganizationID, ConnectionID: id, ActorType: audit.ActorAdmin, ActorID: p.CredentialID,
		EventType: eventType, ExecutionTimeMS: &ms, Status: audit.StatusSuccess,
	}
	if err != nil {
		e, _ := apierr.From(err)
		ev.Status, ev.ErrorCode = e.AuditStatus, e.Code
	}
	_ = a.Audit.Record(r.Context(), ev) // logged on failure; agreed: never fails the request
	return id, err
}

// decode reads a JSON body of at most maxBodyBytes with no unknown fields.
func (a *API) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil && dec.More() {
		err = errors.New("body must contain a single JSON object")
	}
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, apierr.New(http.StatusRequestEntityTooLarge, "body_too_large", fmt.Sprintf("request body must be at most %d bytes", maxBodyBytes)))
	case errors.Is(err, io.EOF):
		writeError(w, apierr.New(http.StatusBadRequest, "invalid_request", "request body is required"))
	case errors.As(err, &syntaxErr), errors.Is(err, io.ErrUnexpectedEOF):
		writeError(w, apierr.New(http.StatusBadRequest, "invalid_request", "request body is not valid JSON"))
	case errors.As(err, &typeErr):
		writeError(w, apierr.New(http.StatusBadRequest, "invalid_request", fmt.Sprintf("field %q has the wrong type", typeErr.Field)))
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		writeError(w, apierr.New(http.StatusBadRequest, "invalid_request", strings.TrimPrefix(err.Error(), "json: ")))
	default:
		writeError(w, apierr.New(http.StatusBadRequest, "invalid_request", "request body could not be read"))
	}
	return false
}

func (a *API) fail(w http.ResponseWriter, err error) {
	e, internal := apierr.From(err)
	if internal {
		a.Logger.Error("management api request failed", slog.String("detail", err.Error()))
	}
	writeError(w, e)
}

func writeError(w http.ResponseWriter, e *apierr.Error) {
	writeJSON(w, e.HTTPStatus, apierr.Envelope{Error: e})
}

func principal(r *http.Request) auth.Principal {
	p, _ := auth.PrincipalFrom(r.Context()) // requireAdmin always sets it
	return p
}
