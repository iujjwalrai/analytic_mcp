// Package apierr turns application errors into the stable codes and messages that the
// HTTP management API and the MCP tools return. Anything unrecognised becomes
// internal_error with a generic message, so no driver text or stack ever leaks.
package apierr

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"analytic_mcp/internal/audit"
	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/credentials"
	"analytic_mcp/internal/query"
	"analytic_mcp/internal/schema"
)

// Error is the client-facing form of an error.
type Error struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Position int    `json:"position,omitempty"` // for database_error: 1-based offset in the submitted SQL

	HTTPStatus  int          `json:"-"`
	AuditStatus audit.Status `json:"-"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Envelope is the JSON body for every error: {"error":{"code":"...","message":"..."}}.
type Envelope struct {
	Error *Error `json:"error"`
}

// New builds an error for cases the transports detect themselves (bad JSON, missing scope).
func New(status int, code, message string) *Error {
	auditStatus := audit.StatusRejected
	if status >= 500 {
		auditStatus = audit.StatusError
	}
	return &Error{Code: code, Message: message, HTTPStatus: status, AuditStatus: auditStatus}
}

// Common transport-level errors.
var (
	ErrForbidden = func(scope string) *Error {
		return New(http.StatusForbidden, "forbidden", fmt.Sprintf("this key lacks the %q scope", scope))
	}
	ErrConnectionRequired = New(http.StatusBadRequest, "validation_failed", "connection_id: required for keys not pinned to one connection")
)

// From classifies err. internal reports whether it was unrecognised (and should be logged).
func From(err error) (e *Error, internal bool) {
	var (
		apiErr *Error
		valErr *connections.ValidationError
		rejErr *query.RejectedError
		dbErr  *query.DatabaseError
	)
	rejected, failed := audit.StatusRejected, audit.StatusError
	switch {
	case errors.As(err, &apiErr):
		return apiErr, false
	case errors.Is(err, auth.ErrUnauthenticated):
		return &Error{"unauthorized", err.Error(), 0, http.StatusUnauthorized, rejected}, false
	case errors.As(err, &valErr):
		return &Error{"validation_failed", valErr.Error(), 0, http.StatusBadRequest, rejected}, false

	case errors.Is(err, connections.ErrNotFound):
		return &Error{"connection_not_found", err.Error(), 0, http.StatusNotFound, rejected}, false
	case errors.Is(err, connections.ErrDuplicateName):
		return &Error{"duplicate_name", err.Error(), 0, http.StatusConflict, rejected}, false
	case errors.Is(err, connections.ErrBlockedDestination):
		return &Error{"destination_blocked", err.Error(), 0, http.StatusUnprocessableEntity, rejected}, false
	case errors.Is(err, connections.ErrAuthFailed):
		return &Error{"database_auth_failed", err.Error(), 0, http.StatusUnprocessableEntity, failed}, false
	case errors.Is(err, connections.ErrRejected):
		return &Error{"database_rejected", err.Error(), 0, http.StatusUnprocessableEntity, failed}, false
	case errors.Is(err, connections.ErrUnreachable):
		return &Error{"database_unreachable", err.Error(), 0, http.StatusUnprocessableEntity, failed}, false

	case errors.Is(err, credentials.ErrNotFound):
		return &Error{"credential_not_found", err.Error(), 0, http.StatusNotFound, rejected}, false

	case errors.Is(err, schema.ErrSchemaNotFound):
		return &Error{"schema_not_found", err.Error(), 0, http.StatusNotFound, rejected}, false
	case errors.Is(err, schema.ErrTableNotFound):
		return &Error{"table_not_found", err.Error(), 0, http.StatusNotFound, rejected}, false
	case errors.Is(err, schema.ErrIntrospectionFailed):
		return &Error{"introspection_failed", err.Error(), 0, http.StatusBadGateway, failed}, false

	case errors.As(err, &rejErr):
		return &Error{"query_rejected", rejErr.Reason, 0, http.StatusBadRequest, rejected}, false
	case errors.As(err, &dbErr):
		return &Error{"database_error", dbErr.Code + ": " + dbErr.Message, dbErr.Position, http.StatusUnprocessableEntity, failed}, false
	case errors.Is(err, query.ErrTimeout):
		return &Error{"query_timeout", err.Error(), 0, http.StatusGatewayTimeout, failed}, false
	case errors.Is(err, query.ErrBusy):
		return &Error{"busy", err.Error(), 0, http.StatusTooManyRequests, rejected}, false
	case errors.Is(err, query.ErrUnavailable):
		return &Error{"database_unavailable", err.Error(), 0, http.StatusServiceUnavailable, failed}, false

	case errors.Is(err, context.Canceled):
		return &Error{"cancelled", "the request was cancelled", 0, 499, failed}, false
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{"timeout", "the request took too long", 0, http.StatusGatewayTimeout, failed}, false
	}
	return &Error{"internal_error", "internal error", 0, http.StatusInternalServerError, failed}, true
}
