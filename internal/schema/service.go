package schema

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

// DBSource hands out an authorized pool for a connection. connections.Manager
// implements it: it checks organization ownership and active status on every call.
type DBSource interface {
	DB(ctx context.Context, orgID, connID string) (*sql.DB, error)
}

// Service answers schema questions from a per-connection cached Snapshot. Returned
// values share the cached slices: callers must treat them as read-only.
//
// Authorization is never cached: every call first asks DBSource for the pool, which
// fails for another organization's or a revoked connection, before the cache is read.
type Service struct {
	source    DBSource
	inspector Inspector
	ttl       time.Duration
	logger    *slog.Logger
	now       func() time.Time

	mu    sync.Mutex
	cache map[string]*cacheEntry
}

// cacheEntry is filled once by the goroutine that created it; others wait on ready.
type cacheEntry struct {
	ready    chan struct{}
	snap     *Snapshot
	err      error
	loadedAt time.Time
}

// NewService builds a Service. ttl is how long a snapshot is reused.
func NewService(source DBSource, inspector Inspector, ttl time.Duration, logger *slog.Logger) *Service {
	return &Service{
		source:    source,
		inspector: inspector,
		ttl:       ttl,
		logger:    logger,
		now:       time.Now,
		cache:     make(map[string]*cacheEntry),
	}
}

// ListSchemas returns the schemas visible to the connection's role.
func (s *Service) ListSchemas(ctx context.Context, orgID, connID string) ([]Schema, error) {
	snap, err := s.snapshot(ctx, orgID, connID)
	if err != nil {
		return nil, err
	}
	return snap.Schemas, nil
}

// ListTables returns visible tables and views. An empty schema means every schema.
func (s *Service) ListTables(ctx context.Context, orgID, connID, schema string) ([]Table, error) {
	snap, err := s.snapshot(ctx, orgID, connID)
	if err != nil {
		return nil, err
	}
	if schema != "" && !hasSchema(snap, schema) {
		return nil, ErrSchemaNotFound
	}
	out := []Table{}
	for _, t := range snap.Tables {
		if schema == "" || t.Schema == schema {
			out = append(out, t.Table)
		}
	}
	return out, nil
}

// DescribeTable returns columns, keys and indexes of one table. An empty schema means "public".
func (s *Service) DescribeTable(ctx context.Context, orgID, connID, schema, table string) (TableDefinition, error) {
	snap, err := s.snapshot(ctx, orgID, connID)
	if err != nil {
		return TableDefinition{}, err
	}
	if schema == "" {
		schema = "public"
	}
	for _, t := range snap.Tables {
		if t.Schema == schema && t.Name == table {
			return t, nil
		}
	}
	return TableDefinition{}, ErrTableNotFound
}

// GetRelationships returns every foreign key edge between visible tables.
func (s *Service) GetRelationships(ctx context.Context, orgID, connID string) ([]Relationship, error) {
	snap, err := s.snapshot(ctx, orgID, connID)
	if err != nil {
		return nil, err
	}
	return snap.Relationships, nil
}

// Refresh drops the cached snapshot so the next call reloads it. The caller must own
// the connection; the reload itself happens lazily.
func (s *Service) Refresh(ctx context.Context, orgID, connID string) error {
	if _, err := s.source.DB(ctx, orgID, connID); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.cache, connID)
	s.mu.Unlock()
	return nil
}

// Forget drops a connection's cached snapshot without an ownership check. Used after
// the connection was revoked, when Refresh can no longer authorize.
func (s *Service) Forget(connID string) {
	s.mu.Lock()
	delete(s.cache, connID)
	s.mu.Unlock()
}

// snapshot authorizes the caller, then returns a fresh-enough cached snapshot or loads
// one. Concurrent callers for the same connection share a single load. Failed loads
// are not cached.
func (s *Service) snapshot(ctx context.Context, orgID, connID string) (*Snapshot, error) {
	db, err := s.source.DB(ctx, orgID, connID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	e, ok := s.cache[connID]
	if ok {
		select {
		case <-e.ready:
			if e.err != nil || s.now().Sub(e.loadedAt) >= s.ttl {
				ok = false // failed or expired: replace it below
			}
		default: // a load is in flight; wait for it
		}
	}
	if !ok {
		e = &cacheEntry{ready: make(chan struct{})}
		s.cache[connID] = e
		s.mu.Unlock()
		go s.load(ctx, connID, db, e) // exits within loadTimeout
	} else {
		s.mu.Unlock()
	}

	select {
	case <-e.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if e.err != nil {
		return nil, e.err
	}
	return e.snap, nil
}

// loadTimeout bounds one introspection run. The run is detached from the first
// caller's cancellation because other callers may be waiting on the same result.
const loadTimeout = 30 * time.Second

// load fills e and wakes waiters. A failed entry is removed so the next call retries.
func (s *Service) load(ctx context.Context, connID string, db *sql.DB, e *cacheEntry) {
	defer close(e.ready)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loadTimeout)
	defer cancel()
	snap, err := s.inspector.Inspect(ctx, db)
	if err != nil {
		s.logger.Warn("schema introspection failed", slog.String("connection_id", connID), slog.String("detail", err.Error()))
		e.err = ErrIntrospectionFailed
		s.mu.Lock()
		if s.cache[connID] == e {
			delete(s.cache, connID)
		}
		s.mu.Unlock()
		return
	}
	e.snap, e.loadedAt = snap, s.now()
}

func hasSchema(snap *Snapshot, name string) bool {
	for _, sc := range snap.Schemas {
		if sc.Name == name {
			return true
		}
	}
	return false
}
