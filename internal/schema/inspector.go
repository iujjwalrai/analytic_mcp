package schema

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Inspector loads a Snapshot from a database. One implementation per engine.
type Inspector interface {
	Inspect(ctx context.Context, db *sql.DB) (*Snapshot, error)
}

// PostgresInspector reads pg_catalog. Visibility rules:
//   - system schemas (pg_catalog, information_schema, pg_toast*, pg_temp*) are hidden
//   - schemas the role has no USAGE on are hidden
//   - relations the role cannot SELECT from are hidden, as are partitions (their parent is shown)
//   - foreign keys pointing at a hidden table are dropped, so hidden names never leak
type PostgresInspector struct {
	// StatementTimeout bounds each catalog query on the customer database.
	StatementTimeout time.Duration
}

// NewPostgresInspector returns an inspector with a 10s statement timeout.
func NewPostgresInspector() *PostgresInspector {
	return &PostgresInspector{StatementTimeout: 10 * time.Second}
}

const visibleSchemas = `
	SELECT n.oid, n.nspname
	FROM pg_namespace n
	WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
	  AND n.nspname NOT LIKE 'pg\_toast%'
	  AND n.nspname NOT LIKE 'pg\_temp\_%'
	  AND has_schema_privilege(n.oid, 'USAGE')`

const visibleRelations = `
	SELECT c.oid, s.nspname, c.relname, c.relkind, c.reltuples
	FROM pg_class c
	JOIN vs s ON s.oid = c.relnamespace
	WHERE c.relkind IN ('r', 'v', 'm', 'p', 'f')
	  AND NOT c.relispartition
	  AND has_table_privilege(c.oid, 'SELECT')`

// withVisible prefixes a query with the two visibility CTEs (vs = schemas, vr = relations).
func withVisible(query string) string {
	return "WITH vs AS (" + visibleSchemas + "), vr AS (" + visibleRelations + ")\n" + query
}

var (
	schemasQuery = withVisible(`
		SELECT s.nspname, coalesce(obj_description(s.oid, 'pg_namespace'), '')
		FROM vs s ORDER BY s.nspname`)

	tablesQuery = withVisible(`
		SELECT r.nspname, r.relname, r.relkind, r.reltuples::bigint, coalesce(obj_description(r.oid, 'pg_class'), '')
		FROM vr r ORDER BY r.nspname, r.relname`)

	columnsQuery = withVisible(`
		SELECT r.nspname, r.relname, a.attname, format_type(a.atttypid, a.atttypmod), NOT a.attnotnull,
		       coalesce(pg_get_expr(d.adbin, d.adrelid), ''), coalesce(col_description(r.oid, a.attnum), '')
		FROM vr r
		JOIN pg_attribute a ON a.attrelid = r.oid AND a.attnum > 0 AND NOT a.attisdropped
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		ORDER BY r.nspname, r.relname, a.attnum`)

	// Primary keys and foreign keys. Referenced table must be visible too (joined to vr).
	constraintsQuery = withVisible(`
		SELECT r.nspname, r.relname, con.conname, con.contype,
		       to_json(ARRAY(SELECT a.attname FROM unnest(con.conkey) WITH ORDINALITY k(num, ord)
		                     JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.num ORDER BY k.ord)),
		       coalesce(fr.nspname, ''), coalesce(fr.relname, ''),
		       to_json(ARRAY(SELECT a.attname FROM unnest(con.confkey) WITH ORDINALITY k(num, ord)
		                     JOIN pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.num ORDER BY k.ord))
		FROM vr r
		JOIN pg_constraint con ON con.conrelid = r.oid AND con.contype IN ('p', 'f')
		LEFT JOIN vr fr ON fr.oid = con.confrelid
		WHERE con.contype = 'p' OR fr.oid IS NOT NULL
		ORDER BY r.nspname, r.relname, con.conname`)

	indexesQuery = withVisible(`
		SELECT r.nspname, r.relname, ic.relname, i.indisunique, i.indisprimary, am.amname,
		       to_json(ARRAY(SELECT pg_get_indexdef(i.indexrelid, k, true) FROM generate_series(1, i.indnkeyatts) k))
		FROM vr r
		JOIN pg_index i ON i.indrelid = r.oid
		JOIN pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_am am ON am.oid = ic.relam
		ORDER BY r.nspname, r.relname, ic.relname`)
)

type tableKey struct{ schema, name string }

// Inspect loads every visible schema object in one read-only, repeatable-read
// transaction, so the parts of the snapshot agree with each other.
func (p *PostgresInspector) Inspect(ctx context.Context, db *sql.DB) (*Snapshot, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("beginning introspection transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // read-only; nothing to keep

	timeout := fmt.Sprintf("SET LOCAL statement_timeout = %d", p.StatementTimeout.Milliseconds())
	if _, err := tx.ExecContext(ctx, timeout); err != nil {
		return nil, fmt.Errorf("setting statement timeout: %w", err)
	}

	snap := &Snapshot{LoadedAt: time.Now()}
	if snap.Schemas, err = loadSchemas(ctx, tx); err != nil {
		return nil, err
	}

	byKey := map[tableKey]*TableDefinition{}
	if snap.Tables, err = loadTables(ctx, tx); err != nil {
		return nil, err
	}
	for i := range snap.Tables {
		t := &snap.Tables[i]
		byKey[tableKey{t.Schema, t.Name}] = t
	}
	if err := loadColumns(ctx, tx, byKey); err != nil {
		return nil, err
	}
	if snap.Relationships, err = loadConstraints(ctx, tx, byKey); err != nil {
		return nil, err
	}
	if err := loadIndexes(ctx, tx, byKey); err != nil {
		return nil, err
	}
	return snap, nil
}

func loadSchemas(ctx context.Context, tx *sql.Tx) ([]Schema, error) {
	rows, err := tx.QueryContext(ctx, schemasQuery)
	if err != nil {
		return nil, fmt.Errorf("listing schemas: %w", err)
	}
	defer func() { _ = rows.Close() }() // rows.Err below reports failures
	out := []Schema{}
	for rows.Next() {
		var s Schema
		if err := rows.Scan(&s.Name, &s.Description); err != nil {
			return nil, fmt.Errorf("scanning schema: %w", err)
		}
		out = append(out, s)
	}
	return out, wrapRowsErr("listing schemas", rows.Err())
}

func loadTables(ctx context.Context, tx *sql.Tx) ([]TableDefinition, error) {
	rows, err := tx.QueryContext(ctx, tablesQuery)
	if err != nil {
		return nil, fmt.Errorf("listing tables: %w", err)
	}
	defer func() { _ = rows.Close() }() // rows.Err below reports failures
	out := []TableDefinition{}
	for rows.Next() {
		var t TableDefinition
		var relkind string
		if err := rows.Scan(&t.Schema, &t.Name, &relkind, &t.EstimatedRows, &t.Description); err != nil {
			return nil, fmt.Errorf("scanning table: %w", err)
		}
		t.Kind = kindFromRelkind(relkind)
		if t.Kind == KindView || t.Kind == KindForeignTable {
			t.EstimatedRows = -1 // no statistics for these; 0 would wrongly suggest "empty"
		}
		t.Columns, t.PrimaryKey, t.ForeignKeys, t.Indexes = []Column{}, []string{}, []ForeignKey{}, []Index{}
		out = append(out, t)
	}
	return out, wrapRowsErr("listing tables", rows.Err())
}

func loadColumns(ctx context.Context, tx *sql.Tx, byKey map[tableKey]*TableDefinition) error {
	rows, err := tx.QueryContext(ctx, columnsQuery)
	if err != nil {
		return fmt.Errorf("listing columns: %w", err)
	}
	defer func() { _ = rows.Close() }() // rows.Err below reports failures
	for rows.Next() {
		var k tableKey
		var c Column
		if err := rows.Scan(&k.schema, &k.name, &c.Name, &c.Type, &c.Nullable, &c.Default, &c.Description); err != nil {
			return fmt.Errorf("scanning column: %w", err)
		}
		if t := byKey[k]; t != nil {
			t.Columns = append(t.Columns, c)
		}
	}
	return wrapRowsErr("listing columns", rows.Err())
}

func loadConstraints(ctx context.Context, tx *sql.Tx, byKey map[tableKey]*TableDefinition) ([]Relationship, error) {
	rows, err := tx.QueryContext(ctx, constraintsQuery)
	if err != nil {
		return nil, fmt.Errorf("listing constraints: %w", err)
	}
	defer func() { _ = rows.Close() }() // rows.Err below reports failures
	rels := []Relationship{}
	for rows.Next() {
		var k tableKey
		var name, contype, refSchema, refTable string
		var colsJSON, refColsJSON []byte
		if err := rows.Scan(&k.schema, &k.name, &name, &contype, &colsJSON, &refSchema, &refTable, &refColsJSON); err != nil {
			return nil, fmt.Errorf("scanning constraint: %w", err)
		}
		cols, refCols, err := decodeNames(colsJSON, refColsJSON)
		if err != nil {
			return nil, err
		}
		t := byKey[k]
		if t == nil {
			continue
		}
		switch contype {
		case "p":
			t.PrimaryKey = cols
		case "f":
			t.ForeignKeys = append(t.ForeignKeys, ForeignKey{
				Name: name, Columns: cols, ReferencedSchema: refSchema, ReferencedTable: refTable, ReferencedColumns: refCols,
			})
			rels = append(rels, Relationship{
				Name: name, FromSchema: k.schema, FromTable: k.name, FromColumns: cols,
				ToSchema: refSchema, ToTable: refTable, ToColumns: refCols,
			})
		}
	}
	return rels, wrapRowsErr("listing constraints", rows.Err())
}

func loadIndexes(ctx context.Context, tx *sql.Tx, byKey map[tableKey]*TableDefinition) error {
	rows, err := tx.QueryContext(ctx, indexesQuery)
	if err != nil {
		return fmt.Errorf("listing indexes: %w", err)
	}
	defer func() { _ = rows.Close() }() // rows.Err below reports failures
	for rows.Next() {
		var k tableKey
		var ix Index
		var colsJSON []byte
		if err := rows.Scan(&k.schema, &k.name, &ix.Name, &ix.Unique, &ix.Primary, &ix.Method, &colsJSON); err != nil {
			return fmt.Errorf("scanning index: %w", err)
		}
		if err := json.Unmarshal(colsJSON, &ix.Columns); err != nil {
			return fmt.Errorf("decoding index columns: %w", err)
		}
		if t := byKey[k]; t != nil {
			t.Indexes = append(t.Indexes, ix)
		}
	}
	return wrapRowsErr("listing indexes", rows.Err())
}

func decodeNames(a, b []byte) ([]string, []string, error) {
	var x, y []string
	if err := json.Unmarshal(a, &x); err != nil {
		return nil, nil, fmt.Errorf("decoding constraint columns: %w", err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		return nil, nil, fmt.Errorf("decoding referenced columns: %w", err)
	}
	if x == nil {
		x = []string{}
	}
	if y == nil {
		y = []string{}
	}
	return x, y, nil
}

func kindFromRelkind(k string) TableKind {
	switch k {
	case "v":
		return KindView
	case "m":
		return KindMaterializedView
	case "p":
		return KindPartitionedTable
	case "f":
		return KindForeignTable
	default:
		return KindTable
	}
}

func wrapRowsErr(what string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
