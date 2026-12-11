package connections

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"uuid"

	"github.com/jackc/pgx/v5/pgconn"
)

// Repository stores connections in the platform database. Every read and write is
// scoped by organization: a connection id from another organization behaves exactly
// like one that does not exist.
type Repository struct {
	db *sql.DB
}

// NewRepository returns a Repository backed by the platform database.
func NewRepository(db *sql.DB) *Repository {
	return &Repository{db: db}
}

const selectColumns = `id, organization_id, name, engine, host, port, database_name, username,
	ssl_mode, status, created_at, updated_at`

func scanConnection(row interface{ Scan(...any) error }, extra ...any) (Connection, error) {
	var c Connection
	dest := append([]any{
		&c.ID, &c.OrganizationID, &c.Name, &c.Engine, &c.Host, &c.Port, &c.Database, &c.Username,
		&c.SSLMode, &c.Status, &c.CreatedAt, &c.UpdatedAt,
	}, extra...)
	err := row.Scan(dest...)
	return c, err
}

// Insert stores a new active connection with its sealed credentials.
func (r *Repository) Insert(ctx context.Context, c Connection, sealed []byte) (Connection, error) {
	row := r.db.QueryRowContext(ctx,
		`INSERT INTO database_connections
		   (id, organization_id, name, engine, host, port, database_name, username, ssl_mode, encrypted_credentials)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING `+selectColumns,
		c.ID, c.OrganizationID, c.Name, c.Engine, c.Host, c.Port, c.Database, c.Username, c.SSLMode, sealed,
	)
	out, err := scanConnection(row)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation on (organization_id, name)
			return Connection{}, ErrDuplicateName
		}
		return Connection{}, fmt.Errorf("inserting connection: %w", err)
	}
	return out, nil
}

// GetForOrg returns a connection (any status) and its sealed credentials.
func (r *Repository) GetForOrg(ctx context.Context, orgID, id string) (Connection, []byte, error) {
	if !validUUID(orgID) || !validUUID(id) {
		return Connection{}, nil, ErrNotFound
	}
	var sealed []byte
	row := r.db.QueryRowContext(ctx,
		`SELECT `+selectColumns+`, encrypted_credentials
		 FROM database_connections WHERE id = $1 AND organization_id = $2`, id, orgID)
	c, err := scanConnection(row, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return Connection{}, nil, ErrNotFound
	}
	if err != nil {
		return Connection{}, nil, fmt.Errorf("loading connection: %w", err)
	}
	return c, sealed, nil
}

// ListForOrg returns the organization's connections, newest first.
func (r *Repository) ListForOrg(ctx context.Context, orgID string) ([]Connection, error) {
	if !validUUID(orgID) {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT `+selectColumns+` FROM database_connections
		 WHERE organization_id = $1 ORDER BY created_at DESC, id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("listing connections: %w", err)
	}
	defer func() { _ = rows.Close() }() // read-only; rows.Err below reports iteration failures

	var out []Connection
	for rows.Next() {
		c, err := scanConnection(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning connection: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing connections: %w", err)
	}
	return out, nil
}

// Revoke marks an active connection revoked. Revoking twice returns ErrNotFound.
func (r *Repository) Revoke(ctx context.Context, orgID, id string) error {
	if !validUUID(orgID) || !validUUID(id) {
		return ErrNotFound
	}
	res, err := r.db.ExecContext(ctx,
		`UPDATE database_connections SET status = 'revoked', updated_at = now()
		 WHERE id = $1 AND organization_id = $2 AND status = 'active'`, id, orgID)
	if err != nil {
		return fmt.Errorf("revoking connection: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoking connection: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// validUUID keeps malformed ids away from Postgres, which would otherwise fail the
// query with a type error instead of a clean not-found.
func validUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}
