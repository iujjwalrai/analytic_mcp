// Package organization manages tenants and their management (admin) keys.
package organization

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"analytic_mcp/internal/auth"
)

// ErrInvalidName is returned for an empty or overlong organization name.
var ErrInvalidName = errors.New("organization name must be 1-200 characters")

// Organization is a customer or workspace. Every other platform record belongs to one.
type Organization struct {
	ID        string
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Service creates organizations and issues their admin keys.
type Service struct {
	db *sql.DB
}

// NewService returns a Service backed by the platform database.
func NewService(db *sql.DB) *Service {
	return &Service{db: db}
}

// Create inserts an organization together with its first admin key in one transaction.
// The returned plaintext key is shown once; only its hash is stored.
func (s *Service) Create(ctx context.Context, name string) (Organization, string, error) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 200 {
		return Organization{}, "", ErrInvalidName
	}
	key, hash, err := auth.GenerateKey(auth.KindAdmin)
	if err != nil {
		return Organization{}, "", err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Organization{}, "", fmt.Errorf("beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after a successful commit

	var org Organization
	err = tx.QueryRowContext(ctx,
		`INSERT INTO organizations (name) VALUES ($1)
		 RETURNING id, name, created_at, updated_at`, name,
	).Scan(&org.ID, &org.Name, &org.CreatedAt, &org.UpdatedAt)
	if err != nil {
		return Organization{}, "", fmt.Errorf("inserting organization: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO org_admin_keys (organization_id, name, key_hash) VALUES ($1, $2, $3)`,
		org.ID, "initial", hash,
	); err != nil {
		return Organization{}, "", fmt.Errorf("inserting admin key: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Organization{}, "", fmt.Errorf("committing organization: %w", err)
	}
	return org, key, nil
}

// AuthenticateAdmin resolves an org admin key to its organization. Unknown, revoked or
// malformed keys all return auth.ErrUnauthenticated.
func (s *Service) AuthenticateAdmin(ctx context.Context, key string) (auth.Principal, error) {
	if kind, ok := auth.KindOf(key); !ok || kind != auth.KindAdmin {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	var p auth.Principal
	err := s.db.QueryRowContext(ctx,
		`SELECT id, organization_id FROM org_admin_keys WHERE key_hash = $1 AND revoked_at IS NULL`,
		auth.HashKey(key),
	).Scan(&p.CredentialID, &p.OrganizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	if err != nil {
		return auth.Principal{}, fmt.Errorf("looking up admin key: %w", err)
	}
	p.Kind = auth.KindAdmin
	// Recording use is best effort; a failure must not block an authenticated request.
	_, _ = s.db.ExecContext(ctx,
		`UPDATE org_admin_keys SET last_used_at = now()
		 WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, p.CredentialID)
	return p, nil
}
