package query

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	pg_query "github.com/pganalyze/pg_query_go/v6"

	"analytic_mcp/internal/config"
)

// Errors safe to show to clients.
var (
	ErrTimeout     = errors.New("query exceeded the time limit")
	ErrBusy        = errors.New("too many queries are running on this connection; retry shortly")
	ErrUnavailable = errors.New("database is unavailable")
)

// MaxParams bounds the number of bind parameters.
const MaxParams = 100

// DatabaseError is an error Postgres raised while running the agent's query, such as
// an unknown column or permission denied. Message is about the agent's own SQL and is
// safe to return; connection details are never included.
type DatabaseError struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Position int    `json:"position,omitempty"` // 1-based character offset in the submitted SQL
}

func (e *DatabaseError) Error() string {
	return fmt.Sprintf("database error %s: %s", e.Code, e.Message)
}

// DBSource hands out an authorized pool for a connection (connections.Manager).
type DBSource interface {
	DB(ctx context.Context, orgID, connID string) (*sql.DB, error)
}

// Executor runs validated queries with server-side limits.
type Executor struct {
	source DBSource
	limits config.QueryLimits
	logger *slog.Logger

	mu    sync.Mutex
	slots map[string]chan struct{} // per-connection concurrency semaphores
}

// NewExecutor returns an Executor enforcing limits.
func NewExecutor(source DBSource, limits config.QueryLimits, logger *slog.Logger) *Executor {
	return &Executor{source: source, limits: limits, logger: logger, slots: make(map[string]chan struct{})}
}

const (
	cursorName   = "amcp_cursor"
	cursorPrefix = "DECLARE " + cursorName + " NO SCROLL CURSOR FOR "
	costPrefix   = "EXPLAIN (FORMAT JSON) "
	fetchSize    = 100
)

var fetchSQL = fmt.Sprintf("FETCH FORWARD %d FROM %s", fetchSize, cursorName)

// Execute validates sql, then runs it read-only on the organization's connection and
// returns at most MaxRows rows and MaxBytes of row data. The returned Validation is
// filled whenever validation succeeded, even if execution then failed (for auditing).
func (e *Executor) Execute(ctx context.Context, orgID, connID, sqlText string, params []any) (*Result, Validation, error) {
	v, err := Validate(sqlText)
	if err != nil {
		return nil, Validation{}, err
	}
	if !v.Explain {
		if err := checkWrapped(cursorPrefix+sqlText, isCursor); err != nil {
			return nil, v, err
		}
		if e.limits.MaxCost > 0 {
			if err := checkWrapped(costPrefix+sqlText, isCostExplain); err != nil {
				return nil, v, err
			}
		}
	}
	args, err := bindArgs(params)
	if err != nil {
		return nil, v, err
	}
	db, err := e.source.DB(ctx, orgID, connID)
	if err != nil {
		return nil, v, err
	}

	// The server-side statement_timeout is the real limit; this deadline is a backstop
	// for connect time and network stalls.
	ctx, cancel := context.WithTimeout(ctx, e.limits.Timeout+time.Second)
	defer cancel()

	release, err := e.acquire(ctx, connID)
	if err != nil {
		return nil, v, err
	}
	defer release()

	start := time.Now()
	res, err := e.run(ctx, db, sqlText, args, v.Explain)
	if err != nil {
		return nil, v, e.mapError(ctx, connID, err)
	}
	res.ExecutionTimeMS = time.Since(start).Milliseconds()
	return res, v, nil
}

func (e *Executor) run(ctx context.Context, db *sql.DB, sqlText string, args []any, explain bool) (*Result, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseConn(conn) // runs after the rollback below

	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() // always roll back: nothing a query does is kept

	ms := e.limits.Timeout.Milliseconds()
	for _, set := range []string{
		fmt.Sprintf("SET LOCAL statement_timeout = %d", ms),
		fmt.Sprintf("SET LOCAL idle_in_transaction_session_timeout = %d", 2*ms),
	} {
		if _, err := tx.ExecContext(ctx, set); err != nil {
			return nil, err
		}
	}

	res := &Result{Columns: []string{}, Rows: [][]any{}}
	acc := accumulator{res: res, maxRows: e.limits.MaxRows, maxBytes: e.limits.MaxBytes}

	// Agent statements use describe-exec mode: the extended protocol (one statement per
	// message, enforced by the server) without pgx's per-connection statement cache.
	// Caching would reuse a stale result description for the fixed FETCH text, and
	// would fill the cache with one-off agent queries.
	args = append([]any{pgx.QueryExecModeDescribeExec}, args...)

	if explain {
		rows, err := tx.QueryContext(ctx, sqlText, args...)
		if err != nil {
			return nil, err
		}
		_, err = acc.consume(rows)
		return res, err
	}

	if e.limits.MaxCost > 0 {
		if err := e.checkCost(ctx, tx, sqlText, args); err != nil {
			return nil, err
		}
	}

	// A cursor lets us stop the database from producing rows we would discard.
	if _, err := tx.ExecContext(ctx, cursorPrefix+sqlText, args...); err != nil {
		return nil, atOffset(err, len(cursorPrefix))
	}
	for {
		rows, err := tx.QueryContext(ctx, fetchSQL, pgx.QueryExecModeDescribeExec)
		if err != nil {
			return nil, atOffset(err, len(cursorPrefix))
		}
		n, err := acc.consume(rows)
		if err != nil {
			return nil, atOffset(err, len(cursorPrefix))
		}
		if res.Truncated || n < fetchSize {
			return res, nil
		}
	}
}

// checkCost asks the planner for the query's estimated cost without running it, and
// refuses the query if the estimate is over MaxCost. Estimates can be wrong, so the
// statement timeout stays the real bound; this stops plainly heavy queries before they
// put any load on the customer's database.
func (e *Executor) checkCost(ctx context.Context, tx *sql.Tx, sqlText string, args []any) error {
	var plan []byte
	if err := tx.QueryRowContext(ctx, costPrefix+sqlText, args...).Scan(&plan); err != nil {
		return atOffset(err, len(costPrefix))
	}
	var plans []struct {
		Plan struct {
			TotalCost float64 `json:"Total Cost"`
		}
	}
	if err := json.Unmarshal(plan, &plans); err != nil {
		return fmt.Errorf("reading the query plan: %w", err)
	}
	if len(plans) != 1 {
		return fmt.Errorf("reading the query plan: got %d plans, want 1", len(plans))
	}
	if cost := plans[0].Plan.TotalCost; cost > float64(e.limits.MaxCost) {
		return &RejectedError{Reason: fmt.Sprintf(
			"estimated cost %.0f is over the limit of %d; filter, aggregate or add a LIMIT so it reads less data",
			cost, e.limits.MaxCost)}
	}
	return nil
}

// sqlOffset marks an error from a statement that puts a prefix before the agent's SQL,
// so an error position can be reported in the agent's own SQL.
type sqlOffset struct {
	err    error
	offset int
}

func (e *sqlOffset) Error() string { return e.err.Error() }
func (e *sqlOffset) Unwrap() error { return e.err }

func atOffset(err error, offset int) error { return &sqlOffset{err: err, offset: offset} }

// releaseTimeout bounds the cleanup after a query, which runs even if the request's
// context has ended.
const releaseTimeout = time.Second

// releaseConn returns conn to the pool with no session state left by the query.
// Advisory locks belong to the session, not the transaction, so the rollback does not
// release them. If they cannot be released, the connection is closed instead, which
// drops them.
func releaseConn(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_unlock_all()"); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn }) // makes database/sql discard it
	}
	_ = conn.Close() // returns it to the pool, or finishes discarding it; nothing to report
}

// accumulator collects rows across FETCH batches and applies the row and byte limits.
type accumulator struct {
	res      *Result
	maxRows  int
	maxBytes int
	bytes    int
	types    []string
}

// consume reads one result set and returns how many rows it contained.
func (a *accumulator) consume(rows *sql.Rows) (int, error) {
	defer func() { _ = rows.Close() }() // rows.Err below reports failures

	if a.types == nil {
		cols, err := rows.ColumnTypes()
		if err != nil {
			return 0, err
		}
		for _, c := range cols {
			a.res.Columns = append(a.res.Columns, c.Name())
			a.types = append(a.types, c.DatabaseTypeName())
		}
	}

	n := 0
	for rows.Next() {
		n++
		if a.res.Truncated {
			continue // drain the rest of this batch without keeping it
		}
		if a.res.RowCount >= a.maxRows {
			a.res.Truncated, a.res.TruncatedReason = true, TruncatedMaxRows
			continue
		}
		raw := make([]any, len(a.types))
		ptrs := make([]any, len(raw))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		row := make([]any, len(raw))
		for i, v := range raw {
			row[i] = normalize(v, a.types[i])
		}
		encoded, err := json.Marshal(row)
		if err != nil {
			return n, fmt.Errorf("encoding row: %w", err)
		}
		if a.bytes+len(encoded) > a.maxBytes {
			a.res.Truncated, a.res.TruncatedReason = true, TruncatedMaxBytes
			continue
		}
		a.bytes += len(encoded)
		a.res.Rows = append(a.res.Rows, row)
		a.res.RowCount++
	}
	return n, rows.Err()
}

// acquire takes one of the connection's concurrency slots, waiting until ctx expires.
func (e *Executor) acquire(ctx context.Context, connID string) (func(), error) {
	e.mu.Lock()
	slot, ok := e.slots[connID]
	if !ok {
		slot = make(chan struct{}, e.limits.MaxConcurrent)
		e.slots[connID] = slot
	}
	e.mu.Unlock()

	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ErrBusy
	}
}

// mapError turns driver errors into client-safe errors and logs the detail.
func (e *Executor) mapError(ctx context.Context, connID string, err error) error {
	var pgErr *pgconn.PgError
	var tooBig *pgproto3.ExceededMaxBodyLenErr
	var rejected *RejectedError
	offset := 0
	if off := (*sqlOffset)(nil); errors.As(err, &off) {
		offset = off.offset
	}
	switch {
	case errors.As(err, &rejected): // refused by a check that ran inside the transaction
		return rejected
	case errors.As(err, &tooBig): // refused before reading; the connection is discarded
		return &RejectedError{Reason: fmt.Sprintf(
			"a single row is larger than %d MiB; select fewer or smaller columns", config.MaxMessageBytes>>20)}
	case errors.As(err, &pgErr) && pgErr.Code == "57014": // query_canceled (statement_timeout)
		return ErrTimeout
	case errors.As(err, &pgErr) && pgErr.Code == "25006": // read_only_sql_transaction
		return &RejectedError{Reason: "the database refused a write; queries are read-only"}
	case errors.As(err, &pgErr) && len(pgErr.Code) == 5 && pgErr.Code[:2] != "08": // not a connection exception
		pos := int(pgErr.Position)
		if pos > offset {
			pos -= offset // report the position in the agent's SQL, not our wrapper
		}
		return &DatabaseError{Code: pgErr.Code, Message: pgErr.Message, Position: pos}
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return ErrTimeout
	case errors.Is(err, context.Canceled):
		return context.Canceled
	}
	e.logger.Warn("query execution failed", slog.String("connection_id", connID), slog.String("detail", err.Error()))
	return ErrUnavailable
}

// checkWrapped re-parses the agent's SQL with one of our prefixes and requires exactly
// one statement of the expected kind. The extended protocol already refuses several
// statements; this is a second check against any input that lexes differently once
// prefixed.
func checkWrapped(wrapped string, expected func(*pg_query.Node) bool) error {
	tree, err := pg_query.Parse(wrapped)
	if err != nil || len(tree.Stmts) != 1 || !expected(tree.Stmts[0].Stmt) {
		return &RejectedError{Reason: "query could not be prepared for safe execution"}
	}
	return nil
}

func isCursor(n *pg_query.Node) bool { return n.GetDeclareCursorStmt() != nil }

// isCostExplain accepts only our EXPLAIN (FORMAT JSON), never one that gained options
// such as ANALYZE, which would run the query.
func isCostExplain(n *pg_query.Node) bool {
	ex := n.GetExplainStmt()
	return ex != nil && len(ex.Options) == 1 && ex.Options[0].GetDefElem().GetDefname() == "format"
}

// bindArgs accepts only JSON scalars as parameters. Whole-number floats (how JSON
// numbers arrive) become int64 so they bind cleanly to integer columns.
func bindArgs(params []any) ([]any, error) {
	if len(params) > MaxParams {
		return nil, &RejectedError{Reason: fmt.Sprintf("at most %d parameters are allowed", MaxParams)}
	}
	args := make([]any, len(params))
	for i, p := range params {
		switch x := p.(type) {
		case nil, bool, string, int, int64:
			args[i] = x
		case float64:
			if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
				args[i] = int64(x)
			} else {
				args[i] = x
			}
		case json.Number:
			if n, err := x.Int64(); err == nil {
				args[i] = n
			} else {
				args[i] = x.String()
			}
		default:
			return nil, &RejectedError{Reason: fmt.Sprintf("parameter $%d must be a string, number, boolean or null", i+1)}
		}
	}
	return args, nil
}
