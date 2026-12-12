//go:build integration

package audit_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"analytic_mcp/internal/audit"
	"analytic_mcp/internal/organization"
	"analytic_mcp/internal/testutil/pgtest"
)

func TestRecordAndList(t *testing.T) {
	ctx := context.Background()
	env, err := pgtest.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Terminate(ctx) })
	db, err := env.MigratedPlatform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	orgs := organization.NewService(db)
	a, _, err := orgs.Create(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := orgs.Create(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	rec := audit.NewRecorder(db, slog.New(slog.NewJSONHandler(&logs, nil)))
	actor := "8f2c3a4e-0000-4000-8000-000000000001"
	ms := int64(42)

	events := []audit.Event{
		{OrganizationID: a.ID, ConnectionID: "6a1d2c3b-0000-4000-8000-000000000002", ActorType: audit.ActorAgent, ActorID: actor,
			EventType: "query.execute", QueryFingerprint: "0b4ec38d9ea2dda6", ExecutionTimeMS: &ms, Status: audit.StatusSuccess},
		{OrganizationID: a.ID, ConnectionID: "conn_123", ActorType: audit.ActorAgent, ActorID: actor,
			EventType: "query.execute", Status: audit.StatusRejected, ErrorCode: "query_rejected"},
		{OrganizationID: b.ID, ActorType: audit.ActorAdmin, ActorID: actor, EventType: "connection.register", Status: audit.StatusSuccess},
	}
	for _, e := range events {
		if err := rec.Record(ctx, e); err != nil {
			t.Fatalf("Record(%s): %v", e.EventType, err)
		}
	}

	got, err := rec.List(ctx, a.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("org A events = %d, want 2 (org B's must not appear)", len(got))
	}
	// Newest first: the rejected one, whose malformed connection id was stored as empty.
	if got[0].Status != audit.StatusRejected || got[0].ConnectionID != "" || got[0].ErrorCode != "query_rejected" {
		t.Errorf("newest event = %+v", got[0])
	}
	if got[1].QueryFingerprint != "0b4ec38d9ea2dda6" || got[1].ExecutionTimeMS == nil || *got[1].ExecutionTimeMS != 42 {
		t.Errorf("success event = %+v", got[1])
	}
	if got[0].ExecutionTimeMS != nil {
		t.Error("rejected event has an execution time")
	}

	if one, err := rec.List(ctx, a.ID, 1); err != nil || len(one) != 1 {
		t.Errorf("limit 1 = %d, %v", len(one), err)
	}
	if none, err := rec.List(ctx, "not-a-uuid", 10); err != nil || len(none) != 0 {
		t.Errorf("malformed org = %d, %v; want empty", len(none), err)
	}

	if n := strings.Count(logs.String(), `"msg":"audit event"`); n != 3 {
		t.Errorf("audit log lines = %d, want 3", n)
	}

	t.Run("a failed write is reported and still logged", func(t *testing.T) {
		logs.Reset()
		err := rec.Record(ctx, audit.Event{OrganizationID: "11111111-1111-4111-8111-111111111111", ActorType: audit.ActorAgent,
			ActorID: actor, EventType: "query.execute", Status: audit.StatusSuccess}) // unknown org: FK violation
		if err == nil {
			t.Fatal("Record for a missing org succeeded")
		}
		if !strings.Contains(logs.String(), `"msg":"audit event"`) || !strings.Contains(logs.String(), "audit write failed") {
			t.Errorf("logs = %s", logs.String())
		}
	})
}
