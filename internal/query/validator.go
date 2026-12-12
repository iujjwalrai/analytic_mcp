// Package query validates and executes agent-written SQL against customer databases.
//
// Safety is layered: the validator here parses the SQL with Postgres's own parser and
// allows only a single SELECT (or EXPLAIN of one); the executor then runs it inside a
// read-only transaction with a statement timeout, row and byte limits, and a
// per-connection concurrency cap. The customer's database role should also be read-only.
package query

import (
	"fmt"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// MaxQueryLength bounds the SQL text accepted for parsing.
const MaxQueryLength = 100_000

// RejectedError means the SQL was refused before reaching the database.
// Reason is written for the agent and is safe to return.
type RejectedError struct {
	Reason string
}

func (e *RejectedError) Error() string { return "query rejected: " + e.Reason }

func reject(format string, args ...any) error {
	return &RejectedError{Reason: fmt.Sprintf(format, args...)}
}

// Validation is what the validator learned about an accepted query.
type Validation struct {
	// Fingerprint identifies the query shape with literals removed (used for audit).
	Fingerprint string
	// Explain is true for EXPLAIN statements, which return a plan instead of rows.
	Explain bool
}

// restrictedSchemas may not be referenced. Agents use the schema tools instead.
var restrictedSchemas = map[string]bool{
	"pg_catalog":         true,
	"information_schema": true,
	"pg_toast":           true,
}

// deniedFunctionPrefixes block functions that sleep, touch the server's files or
// configuration, signal other sessions, take locks, change sequences, open outbound
// connections, or run SQL passed as a string (which would bypass this validator).
var deniedFunctionPrefixes = []string{
	"pg_sleep",
	"pg_read_", "pg_ls_", "pg_stat_file", "pg_file_",
	"lo_",
	"dblink",
	"set_config", "current_setting", "pg_reload_conf", "pg_rotate_logfile",
	"pg_terminate_backend", "pg_cancel_backend", "pg_signal_backend",
	"pg_advisory", "pg_try_advisory",
	"nextval", "setval",
	"pg_notify",
	"pg_logical_", "pg_replication_", "pg_create_", "pg_drop_", "pg_copy_",
	"pg_switch_wal", "pg_backup_", "pg_promote", "pg_export_snapshot", "pg_stat_reset",
	"query_to_xml", "query_to_xmlschema", "query_to_xml_and_xmlschema",
	"cursor_to_xml", "cursor_to_xmlschema",
	"table_to_xml", "table_to_xmlschema", "table_to_xml_and_xmlschema",
	"schema_to_xml", "schema_to_xmlschema", "schema_to_xml_and_xmlschema",
	"database_to_xml", "database_to_xmlschema", "database_to_xml_and_xmlschema",
}

// Validate parses sql and returns an error unless it is exactly one read-only SELECT
// (or EXPLAIN without ANALYZE of one) that passes every rule.
func Validate(sql string) (Validation, error) {
	if strings.TrimSpace(sql) == "" {
		return Validation{}, reject("query is empty")
	}
	if len(sql) > MaxQueryLength {
		return Validation{}, reject("query is longer than %d bytes", MaxQueryLength)
	}

	tree, err := pg_query.Parse(sql)
	if err != nil {
		return Validation{}, reject("syntax error: %s", err.Error())
	}
	if len(tree.Stmts) != 1 {
		return Validation{}, reject("exactly one statement is allowed, got %d", len(tree.Stmts))
	}

	var v Validation
	stmt := tree.Stmts[0].Stmt
	switch {
	case stmt.GetSelectStmt() != nil:
	case stmt.GetExplainStmt() != nil:
		ex := stmt.GetExplainStmt()
		for _, opt := range ex.Options {
			if strings.EqualFold(opt.GetDefElem().GetDefname(), "analyze") {
				return Validation{}, reject("EXPLAIN ANALYZE is not allowed because it executes the query")
			}
		}
		if ex.Query.GetSelectStmt() == nil {
			return Validation{}, reject("EXPLAIN is only allowed for SELECT statements")
		}
		v.Explain = true
	default:
		return Validation{}, reject("only SELECT statements are allowed, got %s", statementName(stmt))
	}

	if err := walk(tree.ProtoReflect(), checkNode); err != nil {
		return Validation{}, err
	}

	fp, err := pg_query.Fingerprint(sql)
	if err != nil {
		return Validation{}, reject("could not fingerprint query")
	}
	v.Fingerprint = fp
	return v, nil
}

// checkNode applies the per-node rules anywhere in the tree, including subqueries,
// CTEs, set operations and lateral joins.
func checkNode(m proto.Message) error {
	switch n := m.(type) {
	case *pg_query.SelectStmt:
		if n.IntoClause != nil {
			return reject("SELECT INTO is not allowed")
		}
		if len(n.LockingClause) > 0 {
			return reject("row locking (FOR UPDATE / FOR SHARE) is not allowed")
		}
	case *pg_query.CommonTableExpr:
		if n.Ctequery.GetSelectStmt() == nil {
			return reject("WITH clauses may only contain SELECT (data-modifying CTE %q)", n.Ctename)
		}
	case *pg_query.RangeVar:
		schema := strings.ToLower(n.Schemaname)
		if restrictedSchemas[schema] || strings.HasPrefix(schema, "pg_temp") || strings.HasPrefix(schema, "pg_toast") {
			return reject("schema %q is not allowed; use the schema tools instead", n.Schemaname)
		}
		// pg_catalog is searched implicitly, so unqualified pg_* names reach system catalogs.
		if schema == "" && strings.HasPrefix(strings.ToLower(n.Relname), "pg_") {
			return reject("system catalog %q is not allowed; use the schema tools instead", n.Relname)
		}
	case *pg_query.FuncCall:
		if name := funcName(n); deniedFunction(name) {
			return reject("function %s() is not allowed", name)
		}
	}
	return nil
}

// walk visits every message in the tree depth-first using protobuf reflection, so no
// node type can be missed when the parser grows new ones.
func walk(m protoreflect.Message, visit func(proto.Message) error) error {
	if err := visit(m.Interface()); err != nil {
		return err
	}
	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		if fd.Message() == nil || fd.IsMap() {
			return true
		}
		if fd.IsList() {
			list := val.List()
			for i := 0; i < list.Len() && err == nil; i++ {
				err = walk(list.Get(i).Message(), visit)
			}
		} else {
			err = walk(val.Message(), visit)
		}
		return err == nil
	})
	return err
}

// funcName returns the unqualified, lower-cased function name.
func funcName(f *pg_query.FuncCall) string {
	if len(f.Funcname) == 0 {
		return ""
	}
	return strings.ToLower(f.Funcname[len(f.Funcname)-1].GetString_().GetSval())
}

func deniedFunction(name string) bool {
	for _, p := range deniedFunctionPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// statementName turns a node like insert_stmt into "INSERT" for error messages.
func statementName(n *pg_query.Node) string {
	if n == nil || n.Node == nil {
		return "an empty statement"
	}
	name := fmt.Sprintf("%T", n.Node)                  // *pg_query.Node_InsertStmt
	name = strings.TrimPrefix(name, "*pg_query.Node_") // InsertStmt
	name = strings.TrimSuffix(name, "Stmt")
	return strings.ToUpper(name)
}
