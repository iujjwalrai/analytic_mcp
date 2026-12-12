package auth

import (
	"context"
	"errors"
	"slices"
	"time"
)

// Scopes an agent credential can hold.
const (
	ScopeSchemaRead   = "schema:read"   // list_connections, list_schemas, list_tables, describe_table, get_relationships
	ScopeQueryExecute = "query:execute" // execute_sql
)

// AllScopes is every scope, in a stable order.
var AllScopes = []string{ScopeSchemaRead, ScopeQueryExecute}

// ErrUnauthenticated means a key was missing, malformed, unknown, revoked or expired.
// The cases are deliberately not distinguished.
var ErrUnauthenticated = errors.New("invalid or expired API key")

// Principal is the authenticated caller of one request.
type Principal struct {
	Kind           KeyKind
	OrganizationID string
	CredentialID   string // id of the agent credential or org admin key
	// ConnectionID pins an agent credential to one connection; empty means any
	// connection of the organization. Always empty for admin keys.
	ConnectionID string
	Scopes       []string  // agent keys only
	ExpiresAt    time.Time // zero for keys that do not expire (admin keys)
}

// HasScope reports whether the principal may use scope.
func (p Principal) HasScope(scope string) bool {
	return slices.Contains(p.Scopes, scope)
}

type principalKey struct{}

// WithPrincipal stores p in ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal stored by WithPrincipal.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}
