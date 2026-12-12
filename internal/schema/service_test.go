package schema

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var errDenied = errors.New("connection not found")

// fakeSource authorizes only org "org-a" on connection "c1".
type fakeSource struct{ calls atomic.Int32 }

func (f *fakeSource) DB(_ context.Context, orgID, connID string) (*sql.DB, error) {
	f.calls.Add(1)
	if orgID != "org-a" || connID != "c1" {
		return nil, errDenied
	}
	return nil, nil // the fake inspector never touches the pool
}

type fakeInspector struct {
	calls atomic.Int32
	fail  atomic.Bool
	gate  chan struct{} // if set, Inspect blocks until it is closed
}

func (f *fakeInspector) Inspect(ctx context.Context, _ *sql.DB) (*Snapshot, error) {
	f.calls.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	if f.fail.Load() {
		return nil, errors.New("pq: connection refused at 10.0.0.1")
	}
	return &Snapshot{
		Schemas: []Schema{{Name: "public"}, {Name: "sales"}},
		Tables: []TableDefinition{
			{Table: Table{Schema: "public", Name: "orders", Kind: KindTable}},
			{Table: Table{Schema: "sales", Name: "orders", Kind: KindTable}},
			{Table: Table{Schema: "sales", Name: "leads", Kind: KindView}},
		},
		Relationships: []Relationship{{Name: "fk"}},
	}, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func newTestService(insp *fakeInspector) (*Service, *fakeSource, *clock) {
	src := &fakeSource{}
	clk := &clock{t: time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)}
	s := NewService(src, insp, 5*time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.now = clk.now
	return s, src, clk
}

func TestCachesWithinTTLAndReloadsAfter(t *testing.T) {
	insp := &fakeInspector{}
	s, _, clk := newTestService(insp)
	ctx := context.Background()

	for range 3 {
		if _, err := s.ListSchemas(ctx, "org-a", "c1"); err != nil {
			t.Fatal(err)
		}
	}
	if n := insp.calls.Load(); n != 1 {
		t.Fatalf("Inspect calls within TTL = %d, want 1", n)
	}

	clk.add(5 * time.Minute)
	if _, err := s.ListSchemas(ctx, "org-a", "c1"); err != nil {
		t.Fatal(err)
	}
	if n := insp.calls.Load(); n != 2 {
		t.Fatalf("Inspect calls after TTL = %d, want 2", n)
	}
}

func TestRefreshForcesReload(t *testing.T) {
	insp := &fakeInspector{}
	s, _, _ := newTestService(insp)
	ctx := context.Background()

	_, _ = s.ListSchemas(ctx, "org-a", "c1")
	if err := s.Refresh(ctx, "org-a", "c1"); err != nil {
		t.Fatal(err)
	}
	_, _ = s.ListSchemas(ctx, "org-a", "c1")
	if n := insp.calls.Load(); n != 2 {
		t.Fatalf("Inspect calls = %d, want 2", n)
	}
}

func TestAuthorizationIsCheckedEvenWhenCached(t *testing.T) {
	insp := &fakeInspector{}
	s, src, _ := newTestService(insp)
	ctx := context.Background()

	if _, err := s.ListSchemas(ctx, "org-a", "c1"); err != nil {
		t.Fatal(err)
	}
	// Same connection id, other organization: the cache must not answer.
	if _, err := s.ListSchemas(ctx, "org-b", "c1"); !errors.Is(err, errDenied) {
		t.Fatalf("other org = %v, want the source's denial", err)
	}
	if err := s.Refresh(ctx, "org-b", "c1"); !errors.Is(err, errDenied) {
		t.Fatalf("Refresh other org = %v, want denial", err)
	}
	if src.calls.Load() != 3 {
		t.Errorf("source calls = %d, want 3 (one per call)", src.calls.Load())
	}
	if insp.calls.Load() != 1 {
		t.Errorf("Inspect calls = %d, want 1", insp.calls.Load())
	}
}

func TestFailedLoadIsNotCachedAndHidesDetail(t *testing.T) {
	insp := &fakeInspector{}
	insp.fail.Store(true)
	s, _, _ := newTestService(insp)
	ctx := context.Background()

	_, err := s.ListSchemas(ctx, "org-a", "c1")
	if !errors.Is(err, ErrIntrospectionFailed) {
		t.Fatalf("error = %v, want ErrIntrospectionFailed", err)
	}
	insp.fail.Store(false)
	if _, err := s.ListSchemas(ctx, "org-a", "c1"); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if n := insp.calls.Load(); n != 2 {
		t.Fatalf("Inspect calls = %d, want 2", n)
	}
}

func TestConcurrentCallersShareOneLoad(t *testing.T) {
	insp := &fakeInspector{gate: make(chan struct{})}
	s, _, _ := newTestService(insp)
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, err := s.ListSchemas(ctx, "org-a", "c1")
			errs <- err
		})
	}
	time.Sleep(50 * time.Millisecond) // let every caller reach the wait
	close(insp.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := insp.calls.Load(); n != 1 {
		t.Fatalf("Inspect calls = %d, want 1", n)
	}
}

func TestCallerCancellationDoesNotBreakTheLoad(t *testing.T) {
	insp := &fakeInspector{gate: make(chan struct{})}
	s, _, _ := newTestService(insp)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.ListSchemas(ctx, "org-a", "c1")
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller = %v, want context.Canceled", err)
	}

	close(insp.gate) // the shared load finishes anyway and is cached
	if _, err := s.ListSchemas(context.Background(), "org-a", "c1"); err != nil {
		t.Fatal(err)
	}
	if n := insp.calls.Load(); n != 1 {
		t.Fatalf("Inspect calls = %d, want 1", n)
	}
}

func TestListTablesAndDescribe(t *testing.T) {
	s, _, _ := newTestService(&fakeInspector{})
	ctx := context.Background()

	all, err := s.ListTables(ctx, "org-a", "c1", "")
	if err != nil || len(all) != 3 {
		t.Fatalf("ListTables all = %d, %v; want 3", len(all), err)
	}
	sales, err := s.ListTables(ctx, "org-a", "c1", "sales")
	if err != nil || len(sales) != 2 {
		t.Fatalf("ListTables sales = %d, %v; want 2", len(sales), err)
	}
	if _, err := s.ListTables(ctx, "org-a", "c1", "internal"); !errors.Is(err, ErrSchemaNotFound) {
		t.Errorf("unknown schema = %v, want ErrSchemaNotFound", err)
	}

	def, err := s.DescribeTable(ctx, "org-a", "c1", "", "orders")
	if err != nil || def.Schema != "public" {
		t.Errorf("DescribeTable default schema = %+v, %v; want public.orders", def.Table, err)
	}
	def, err = s.DescribeTable(ctx, "org-a", "c1", "sales", "orders")
	if err != nil || def.Schema != "sales" {
		t.Errorf("DescribeTable sales.orders = %+v, %v", def.Table, err)
	}
	if _, err := s.DescribeTable(ctx, "org-a", "c1", "public", "nope"); !errors.Is(err, ErrTableNotFound) {
		t.Errorf("missing table = %v, want ErrTableNotFound", err)
	}
	rels, err := s.GetRelationships(ctx, "org-a", "c1")
	if err != nil || len(rels) != 1 {
		t.Errorf("GetRelationships = %d, %v; want 1", len(rels), err)
	}
}
