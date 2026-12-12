// Package audit records who did what against which connection.
//
// Events hold metadata only: the query fingerprint (literals removed), timing, status
// and a stable error code. SQL parameters and result rows are never stored.
package audit

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"
	"uuid"
)

// ActorType says what kind of credential acted.
type ActorType string

const (
	ActorAgent ActorType = "agent"
	ActorAdmin ActorType = "admin"
)

// Status is the outcome of the audited action.
type Status string

const (
	StatusSuccess  Status = "success"
	StatusRejected Status = "rejected" // refused before touching the database (validation, auth)
	StatusError    Status = "error"    // attempted and failed
)

// Event is one audit record.
type Event struct {
	ID               string    `json:"id"`
	OrganizationID   string    `json:"organization_id"`
	ConnectionID     string    `json:"connection_id,omitempty"`
	ActorType        ActorType `json:"actor_type"`
	ActorID          string    `json:"actor_id"`
	EventType        string    `json:"event_type"`
	QueryFingerprint string    `json:"query_fingerprint,omitempty"`
	ExecutionTimeMS  *int64    `json:"execution_time_ms,omitempty"`
	Status           Status    `json:"status"`
	ErrorCode        string    `json:"error_code,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

// Recorder writes and reads audit events in the platform database.
type Recorder struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewRecorder returns a Recorder.
func NewRecorder(db *sql.DB, logger *slog.Logger) *Recorder {
	return &Recorder{db: db, logger: logger}
}

// Record stores e and also emits it as a structured log line, so the trail survives
// even if the insert fails. The returned error lets the caller decide whether a
// failed audit write should fail the request.
func (r *Recorder) Record(ctx context.Context, e Event) error {
	attrs := []slog.Attr{
		slog.String("organization_id", e.OrganizationID),
		slog.String("connection_id", e.ConnectionID),
		slog.String("actor_type", string(e.ActorType)),
		slog.String("actor_id", e.ActorID),
		slog.String("event_type", e.EventType),
		slog.String("status", string(e.Status)),
	}
	if e.QueryFingerprint != "" {
		attrs = append(attrs, slog.String("query_fingerprint", e.QueryFingerprint))
	}
	if e.ExecutionTimeMS != nil {
		attrs = append(attrs, slog.Int64("execution_time_ms", *e.ExecutionTimeMS))
	}
	if e.ErrorCode != "" {
		attrs = append(attrs, slog.String("error_code", e.ErrorCode))
	}
	r.logger.LogAttrs(ctx, slog.LevelInfo, "audit event", attrs...)

	// Audit rows are written even if the request's context was cancelled mid-way.
	ctx = context.WithoutCancel(ctx)
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO audit_events (organization_id, connection_id, actor_type, actor_id, event_type,
		   query_fingerprint, execution_time_ms, status, error_code)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		e.OrganizationID, nullIfEmpty(validOrEmpty(e.ConnectionID)), e.ActorType, e.ActorID, e.EventType,
		nullIfEmpty(e.QueryFingerprint), e.ExecutionTimeMS, e.Status, nullIfEmpty(e.ErrorCode),
	)
	if err != nil {
		r.logger.Error("audit write failed", slog.String("event_type", e.EventType), slog.String("detail", err.Error()))
		return fmt.Errorf("writing audit event: %w", err)
	}
	return nil
}

// MaxListLimit caps one page of audit events.
const MaxListLimit = 500

// List returns the organization's most recent events, newest first. limit is clamped
// to 1..MaxListLimit (0 means 100).
func (r *Recorder) List(ctx context.Context, orgID string, limit int) ([]Event, error) {
	if _, err := uuid.Parse(orgID); err != nil {
		return []Event{}, nil
	}
	switch {
	case limit <= 0:
		limit = 100
	case limit > MaxListLimit:
		limit = MaxListLimit
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, organization_id, coalesce(connection_id::text, ''), actor_type, actor_id, event_type,
		        coalesce(query_fingerprint, ''), execution_time_ms, status, coalesce(error_code, ''), created_at
		 FROM audit_events WHERE organization_id = $1
		 ORDER BY created_at DESC, id LIMIT $2`, orgID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing audit events: %w", err)
	}
	defer func() { _ = rows.Close() }() // rows.Err below reports failures

	out := []Event{}
	for rows.Next() {
		var e Event
		var ms sql.NullInt64
		if err := rows.Scan(&e.ID, &e.OrganizationID, &e.ConnectionID, &e.ActorType, &e.ActorID, &e.EventType,
			&e.QueryFingerprint, &ms, &e.Status, &e.ErrorCode, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning audit event: %w", err)
		}
		if ms.Valid {
			e.ExecutionTimeMS = &ms.Int64
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing audit events: %w", err)
	}
	return out, nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// validOrEmpty drops a malformed connection id (an agent may send anything) so the
// event is still recorded instead of failing on the uuid column.
func validOrEmpty(id string) string {
	if _, err := uuid.Parse(id); err != nil {
		return ""
	}
	return id
}
