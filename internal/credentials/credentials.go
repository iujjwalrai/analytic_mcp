// Package credentials issues, lists, revokes and verifies agent (MCP) keys.
package credentials

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/connections"
)

// Defaults and bounds for new credentials.
const (
	DefaultExpiryDays = 90
	MaxExpiryDays     = 365
)

// ErrNotFound is returned for an unknown credential or one of another organization.
var ErrNotFound = errors.New("credential not found")

// Credential is an agent key's metadata. The key itself is never stored.
type Credential struct {
	ID             string     `json:"id"`
	OrganizationID string     `json:"organization_id"`
	ConnectionID   string     `json:"connection_id,omitempty"`
	Name           string     `json:"name"`
	Scopes         []string   `json:"scopes"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
}

// CreateInput describes a new credential. Zero values take the defaults.
type CreateInput struct {
	Name          string
	ConnectionID  string   // pin to one connection; empty means all connections of the org
	Scopes        []string // default: every scope
	ExpiresInDays int      // default 90, at most 365
}

// ConnectionLookup checks that a connection exists in an organization.
type ConnectionLookup interface {
	Get(ctx context.Context, orgID, id string) (connections.Connection, error)
}

// Service manages agent credentials in the platform database.
type Service struct {
	db    *sql.DB
	conns ConnectionLookup
	now   func() time.Time
}

// NewService returns a Service.
func NewService(db *sql.DB, conns ConnectionLookup) *Service {
	return &Service{db: db, conns: conns, now: time.Now}
}

// Create issues a new agent key and returns its metadata and the plaintext key,
// which is shown once. Invalid input returns *connections.ValidationError.
func (s *Service) Create(ctx context.Context, orgID string, in CreateInput) (Credential, string, error) {
	if !validUUID(orgID) {
		return Credential{}, "", fmt.Errorf("invalid organization id")
	}
	in.Name = strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(in.Name); n < 1 || n > 100 {
		return Credential{}, "", &connections.ValidationError{Field: "name", Message: "must be 1-100 characters"}
	}
	scopes, err := normalizeScopes(in.Scopes)
	if err != nil {
		return Credential{}, "", err
	}
	days := in.ExpiresInDays
	if days == 0 {
		days = DefaultExpiryDays
	}
	if days < 1 || days > MaxExpiryDays {
		return Credential{}, "", &connections.ValidationError{Field: "expires_in_days", Message: fmt.Sprintf("must be between 1 and %d", MaxExpiryDays)}
	}
	if in.ConnectionID != "" {
		c, err := s.conns.Get(ctx, orgID, in.ConnectionID)
		if err != nil {
			return Credential{}, "", err // connections.ErrNotFound for unknown or foreign ids
		}
		if c.Status != connections.StatusActive {
			return Credential{}, "", connections.ErrNotFound
		}
	}

	key, hash, err := auth.GenerateKey(auth.KindAgent)
	if err != nil {
		return Credential{}, "", err
	}
	expires := s.now().Add(time.Duration(days) * 24 * time.Hour)
	row := s.db.QueryRowContext(ctx,
		`INSERT INTO agent_credentials (organization_id, connection_id, name, credential_hash, scopes, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 RETURNING `+selectColumns,
		orgID, nullIfEmpty(in.ConnectionID), in.Name, hash, scopes, expires)
	c, err := scanCredential(row)
	if err != nil {
		return Credential{}, "", fmt.Errorf("inserting credential: %w", err)
	}
	return c, key, nil
}

// List returns the organization's credentials, newest first, including revoked ones.
func (s *Service) List(ctx context.Context, orgID string) ([]Credential, error) {
	if !validUUID(orgID) {
		return []Credential{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+selectColumns+` FROM agent_credentials WHERE organization_id = $1 ORDER BY created_at DESC, id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("listing credentials: %w", err)
	}
	defer func() { _ = rows.Close() }() // rows.Err below reports failures
	out := []Credential{}
	for rows.Next() {
		c, err := scanCredential(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning credential: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing credentials: %w", err)
	}
	return out, nil
}

// Revoke disables a credential immediately. Revoking twice returns ErrNotFound.
func (s *Service) Revoke(ctx context.Context, orgID, id string) error {
	if !validUUID(orgID) || !validUUID(id) {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_credentials SET revoked_at = now()
		 WHERE id = $1 AND organization_id = $2 AND revoked_at IS NULL`, id, orgID)
	if err != nil {
		return fmt.Errorf("revoking credential: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err != nil {
			return fmt.Errorf("revoking credential: %w", err)
		}
		return ErrNotFound
	}
	return nil
}

// Authenticate resolves an agent key to its principal. Malformed, unknown, revoked
// and expired keys all return auth.ErrUnauthenticated.
func (s *Service) Authenticate(ctx context.Context, key string) (auth.Principal, error) {
	if kind, ok := auth.KindOf(key); !ok || kind != auth.KindAgent {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	var p auth.Principal
	var scopesJSON []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT id, organization_id, coalesce(connection_id::text, ''), array_to_json(scopes), expires_at
		 FROM agent_credentials
		 WHERE credential_hash = $1 AND revoked_at IS NULL AND expires_at > now()`,
		auth.HashKey(key),
	).Scan(&p.CredentialID, &p.OrganizationID, &p.ConnectionID, &scopesJSON, &p.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	if err != nil {
		return auth.Principal{}, fmt.Errorf("looking up agent key: %w", err)
	}
	if err := json.Unmarshal(scopesJSON, &p.Scopes); err != nil {
		return auth.Principal{}, fmt.Errorf("decoding scopes: %w", err)
	}
	p.Kind = auth.KindAgent
	// Best effort, and at most once a minute per key to avoid a write on every call.
	_, _ = s.db.ExecContext(ctx,
		`UPDATE agent_credentials SET last_used_at = now()
		 WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, p.CredentialID)
	return p, nil
}

const selectColumns = `id, organization_id, coalesce(connection_id::text, ''), name, array_to_json(scopes),
	created_at, expires_at, revoked_at, last_used_at`

func scanCredential(row interface{ Scan(...any) error }) (Credential, error) {
	var c Credential
	var scopesJSON []byte
	var revoked, lastUsed sql.NullTime
	if err := row.Scan(&c.ID, &c.OrganizationID, &c.ConnectionID, &c.Name, &scopesJSON,
		&c.CreatedAt, &c.ExpiresAt, &revoked, &lastUsed); err != nil {
		return Credential{}, err
	}
	if err := json.Unmarshal(scopesJSON, &c.Scopes); err != nil {
		return Credential{}, fmt.Errorf("decoding scopes: %w", err)
	}
	if revoked.Valid {
		c.RevokedAt = &revoked.Time
	}
	if lastUsed.Valid {
		c.LastUsedAt = &lastUsed.Time
	}
	return c, nil
}

// normalizeScopes defaults to every scope, rejects unknown ones and removes duplicates.
func normalizeScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		return slices.Clone(auth.AllScopes), nil
	}
	var out []string
	for _, sc := range auth.AllScopes { // stable order
		for _, want := range in {
			if want == sc && !slices.Contains(out, sc) {
				out = append(out, sc)
			}
		}
	}
	for _, want := range in {
		if !slices.Contains(auth.AllScopes, want) {
			return nil, &connections.ValidationError{Field: "scopes", Message: fmt.Sprintf("unknown scope %q; allowed: %s", want, strings.Join(auth.AllScopes, ", "))}
		}
	}
	return out, nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func validUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}
