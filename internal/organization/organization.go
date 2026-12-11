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
