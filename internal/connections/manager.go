package connections

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/stdlib"

	"analytic_mcp/internal/config"
	"analytic_mcp/internal/crypto"
)

// Manager owns the connection pools to customer databases. One pool per connection is
// opened lazily and reused for every query; pools are never shared across connections.
type Manager struct {
	repo   *Repository
	sealer *crypto.Sealer
	guard  *Guard
	limits config.PoolSettings
	logger *slog.Logger

	mu    sync.Mutex
	pools map[string]*pool
}

// idleConnTimeout closes customer connections that sit unused, so a connection that
// is rarely queried does not hold sessions open on the customer's server.
const idleConnTimeout = 5 * time.Minute

type pool struct {
	orgID string
	db    *sql.DB
}

// NewManager returns a Manager. Call CloseAll on shutdown.
func NewManager(repo *Repository, sealer *crypto.Sealer, guard *Guard, limits config.PoolSettings, logger *slog.Logger) *Manager {
	return &Manager{
		repo:   repo,
		sealer: sealer,
		guard:  guard,
		limits: limits,
		logger: logger,
		pools:  make(map[string]*pool),
	}
}

// DB returns the pool for an active connection owned by orgID.
//
// Ownership and status are read from the platform database on every call, even when a
// pool is cached, so revocation and tenant checks hold across replicas.
func (m *Manager) DB(ctx context.Context, orgID, connID string) (*sql.DB, error) {
	conn, sealed, err := m.repo.GetForOrg(ctx, orgID, connID)
	if err != nil {
		return nil, err
	}
	if conn.Status != StatusActive {
		return nil, ErrNotFound
	}

	m.mu.Lock()
	if p, ok := m.pools[connID]; ok {
		m.mu.Unlock()
		if p.orgID != orgID { // unreachable given the query above; kept as a second lock on tenancy
			return nil, ErrNotFound
		}
		return p.db, nil
	}
	m.mu.Unlock()

	password, err := m.sealer.Open(sealed, []byte(conn.ID))
	if err != nil {
		m.logger.Error("cannot decrypt connection credentials", slog.String("connection_id", conn.ID))
		return nil, fmt.Errorf("opening credentials: %w", err)
	}
	cfg, err := m.connConfig(conn.Host, conn.Port, conn.Database, conn.Username, string(password), conn.SSLMode)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg) // lazy: no network I/O until first use
	db.SetMaxOpenConns(m.limits.MaxOpenConns)
	db.SetMaxIdleConns(m.limits.MaxIdleConns)
	db.SetConnMaxLifetime(m.limits.ConnLifetime)
	db.SetConnMaxIdleTime(idleConnTimeout)

	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pools[connID]; ok { // another goroutine opened it first
		_ = db.Close() // never used, nothing to flush
		return p.db, nil
	}
	m.pools[connID] = &pool{orgID: orgID, db: db}
	return db, nil
}

// Validate checks that an existing connection can be reached and authenticates.
func (m *Manager) Validate(ctx context.Context, orgID, connID string) error {
	db, err := m.DB(ctx, orgID, connID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, m.limits.ConnectTimeout)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return m.connectError(connID, err)
	}
	return nil
}

// Probe opens a single throwaway connection with unsaved settings, used before a
// connection is registered.
func (m *Manager) Probe(ctx context.Context, in DatabaseConfig) error {
	cfg, err := m.connConfig(in.Host, in.Port, in.Database, in.Username, in.Password, in.SSLMode)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, m.limits.ConnectTimeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return m.connectError("", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }() // best effort; the probe already succeeded
	if err := conn.Ping(ctx); err != nil {
		return m.connectError("", err)
	}
	return nil
}

// Close closes and forgets the pool for connID, if one is open.
func (m *Manager) Close(connID string) error {
	m.mu.Lock()
	p, ok := m.pools[connID]
	delete(m.pools, connID)
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return p.db.Close()
}

// CloseAll closes every pool. Used on shutdown.
func (m *Manager) CloseAll() error {
	m.mu.Lock()
	pools := m.pools
	m.pools = make(map[string]*pool)
	m.mu.Unlock()

	var errs []error
	for id, p := range pools {
		if err := p.db.Close(); err != nil {
			errs = append(errs, fmt.Errorf("closing pool %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// connConfig builds a pgx config. The URL is assembled with net/url so credentials and
// names are escaped, and every dial goes through the Guard.
func (m *Manager) connConfig(host string, port int, database, user, password string, sslMode SSLMode) (*pgx.ConnConfig, error) {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     net.JoinHostPort(host, strconv.Itoa(port)),
		Path:     "/" + database,
		RawQuery: url.Values{"sslmode": {string(sslMode)}, "application_name": {"analytic_mcp"}}.Encode(),
	}
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		// The parse error can quote the URL, which contains the password: never wrap it.
		return nil, &ValidationError{"connection", "settings could not be parsed"}
	}
	cfg.ConnectTimeout = m.limits.ConnectTimeout
	dialer := &net.Dialer{Timeout: m.limits.ConnectTimeout, KeepAlive: 30 * time.Second, Control: m.guard.Control}
	cfg.DialFunc = dialer.DialContext
	cfg.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend {
		f := pgproto3.NewFrontend(r, w)
		f.SetMaxBodyLen(config.MaxMessageBytes)
		return f
	}
	return cfg, nil
}

// connectError maps driver errors to safe sentinel errors and logs the detail.
// pgx connect errors name host, user and database but never the password.
func (m *Manager) connectError(connID string, err error) error {
	var mapped error
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, ErrBlockedDestination):
		mapped = ErrBlockedDestination
	case errors.As(err, &pgErr) && len(pgErr.Code) == 5 && pgErr.Code[:2] == "28": // invalid authorization
		mapped = ErrAuthFailed
	case errors.As(err, &pgErr):
		mapped = ErrRejected
	default:
		mapped = ErrUnreachable
	}
	m.logger.Warn("customer database connect failed",
		slog.String("connection_id", connID),
		slog.String("reason", mapped.Error()),
		slog.String("detail", err.Error()),
	)
	return mapped
}
