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
		if name, ok := builtinName(n.Funcname); !ok || !allowedFunctions[name] {
			return reject("function %s() is not allowed", name)
		}
	case *pg_query.A_Expr:
		switch n.Kind {
		case pg_query.A_Expr_Kind_AEXPR_BETWEEN, pg_query.A_Expr_Kind_AEXPR_NOT_BETWEEN,
			pg_query.A_Expr_Kind_AEXPR_BETWEEN_SYM, pg_query.A_Expr_Kind_AEXPR_NOT_BETWEEN_SYM:
			// The name is the BETWEEN keyword; the comparisons it expands to are built in.
		default:
			if err := checkOperator(n.Name); err != nil {
				return err
			}
		}
	case *pg_query.SubLink: // x op ANY / ALL (subquery)
		if len(n.OperName) > 0 {
			return checkOperator(n.OperName)
		}
	case *pg_query.SortBy: // ORDER BY x USING op
		if len(n.UseOp) > 0 {
			return checkOperator(n.UseOp)
		}
	case *pg_query.RangeTableSample:
		if name, ok := builtinName(n.Method); !ok || !allowedSampleMethods[name] {
			return reject("TABLESAMPLE method %s is not allowed", name)
		}
	}
	return nil
}

func checkOperator(names []*pg_query.Node) error {
	if name, ok := builtinName(names); !ok || !allowedOperators[name] {
		return reject("operator %s is not allowed", name)
	}
	return nil
}

// builtinName returns the name a function, operator or TABLESAMPLE method is called
// by. ok is false when it is qualified with a schema other than pg_catalog, so a
// same-named object in another schema can never be reached. A rejected name is
// returned with its qualification, for the error message.
func builtinName(parts []*pg_query.Node) (name string, ok bool) {
	strs := make([]string, len(parts))
	for i, p := range parts {
		strs[i] = p.GetString_().GetSval()
	}
	switch len(strs) {
	case 1:
		return strs[0], true
	case 2:
		if strs[0] == "pg_catalog" {
			return strs[1], true
		}
	}
	return strings.Join(strs, "."), false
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
