package apierr

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"analytic_mcp/internal/audit"
	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/credentials"
	"analytic_mcp/internal/query"
	"analytic_mcp/internal/schema"
)

func TestFrom(t *testing.T) {
	cases := []struct {
		err      error
		code     string
		status   int
		audit    audit.Status
		internal bool
	}{
		{auth.ErrUnauthenticated, "unauthorized", 401, audit.StatusRejected, false},
		{&connections.ValidationError{Field: "port", Message: "bad"}, "validation_failed", 400, audit.StatusRejected, false},
		{fmt.Errorf("wrapped: %w", connections.ErrNotFound), "connection_not_found", 404, audit.StatusRejected, false},
		{connections.ErrDuplicateName, "duplicate_name", 409, audit.StatusRejected, false},
		{connections.ErrBlockedDestination, "destination_blocked", 422, audit.StatusRejected, false},
		{connections.ErrAuthFailed, "database_auth_failed", 422, audit.StatusError, false},
		{connections.ErrRejected, "database_rejected", 422, audit.StatusError, false},
		{connections.ErrUnreachable, "database_unreachable", 422, audit.StatusError, false},
		{credentials.ErrNotFound, "credential_not_found", 404, audit.StatusRejected, false},
		{schema.ErrSchemaNotFound, "schema_not_found", 404, audit.StatusRejected, false},
		{schema.ErrTableNotFound, "table_not_found", 404, audit.StatusRejected, false},
		{schema.ErrIntrospectionFailed, "introspection_failed", 502, audit.StatusError, false},
		{&query.RejectedError{Reason: "no"}, "query_rejected", 400, audit.StatusRejected, false},
		{&query.DatabaseError{Code: "42703", Message: "column \"x\" does not exist", Position: 8}, "database_error", 422, audit.StatusError, false},
		{query.ErrTimeout, "query_timeout", 504, audit.StatusError, false},
		{query.ErrBusy, "busy", 429, audit.StatusRejected, false},
		{query.ErrUnavailable, "database_unavailable", 503, audit.StatusError, false},
		{ErrForbidden("query:execute"), "forbidden", 403, audit.StatusRejected, false},
		{errors.New("pq: password=secret host=10.0.0.1"), "internal_error", 500, audit.StatusError, true},
	}
	for _, tc := range cases {
		e, internal := From(tc.err)
		if e.Code != tc.code || e.HTTPStatus != tc.status || e.AuditStatus != tc.audit || internal != tc.internal {
			t.Errorf("From(%v) = %s/%d/%s internal=%v, want %s/%d/%s internal=%v",
				tc.err, e.Code, e.HTTPStatus, e.AuditStatus, internal, tc.code, tc.status, tc.audit, tc.internal)
		}
	}
}

func TestUnknownErrorsNeverLeakDetail(t *testing.T) {
	e, _ := From(errors.New("pq: password=secret host=10.0.0.1"))
	if e.Message != "internal error" {
		t.Errorf("message = %q, want generic", e.Message)
	}
}

func TestDatabaseErrorKeepsPosition(t *testing.T) {
	e, _ := From(&query.DatabaseError{Code: "42703", Message: `column "x" does not exist`, Position: 8})
	if e.Position != 8 || e.Message != `42703: column "x" does not exist` {
		t.Errorf("got %+v", e)
	}
	if New(http.StatusBadRequest, "x", "y").AuditStatus != audit.StatusRejected {
		t.Error("4xx New should audit as rejected")
	}
}
