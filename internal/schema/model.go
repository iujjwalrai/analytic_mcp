// Package schema introspects customer databases and serves the result to agents.
//
// Only catalog metadata is read, never table rows. Everything returned here is
// customer-controlled text (names, comments) and must be treated as untrusted data.
package schema

import (
	"errors"
	"time"
)

// Errors safe to show to clients.
var (
	ErrSchemaNotFound      = errors.New("schema not found")
	ErrTableNotFound       = errors.New("table not found")
	ErrIntrospectionFailed = errors.New("could not read database metadata")
)

// TableKind classifies a relation.
type TableKind string

const (
	KindTable            TableKind = "table"
	KindView             TableKind = "view"
	KindMaterializedView TableKind = "materialized_view"
	KindPartitionedTable TableKind = "partitioned_table"
	KindForeignTable     TableKind = "foreign_table"
)

// Schema is a namespace the connection's role may use.
type Schema struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Table is a relation the connection's role may SELECT from.
type Table struct {
	Schema string    `json:"schema"`
	Name   string    `json:"name"`
	Kind   TableKind `json:"kind"`
	// EstimatedRows comes from planner statistics (pg_class.reltuples), not COUNT(*).
	// It is -1 when the table has never been analyzed.
	EstimatedRows int64  `json:"estimated_rows"`
	Description   string `json:"description,omitempty"`
}

// Column describes one column, with its type exactly as Postgres formats it.
type Column struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Nullable    bool   `json:"nullable"`
	Default     string `json:"default,omitempty"`
	Description string `json:"description,omitempty"`
}

// ForeignKey is an outgoing reference from a table.
type ForeignKey struct {
	Name              string   `json:"name"`
	Columns           []string `json:"columns"`
	ReferencedSchema  string   `json:"referenced_schema"`
	ReferencedTable   string   `json:"referenced_table"`
	ReferencedColumns []string `json:"referenced_columns"`
}

// Index describes an index. Columns holds column names or index expressions.
type Index struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Unique  bool     `json:"unique"`
	Primary bool     `json:"primary"`
	Method  string   `json:"method"`
}

// TableDefinition is everything describe_table returns.
type TableDefinition struct {
	Table
	Columns     []Column     `json:"columns"`
	PrimaryKey  []string     `json:"primary_key"`
	ForeignKeys []ForeignKey `json:"foreign_keys"`
	Indexes     []Index      `json:"indexes"`
}

// Relationship is a foreign key edge between two visible tables.
type Relationship struct {
	Name        string   `json:"name"`
	FromSchema  string   `json:"from_schema"`
	FromTable   string   `json:"from_table"`
	FromColumns []string `json:"from_columns"`
	ToSchema    string   `json:"to_schema"`
	ToTable     string   `json:"to_table"`
	ToColumns   []string `json:"to_columns"`
}

// Snapshot is the full visible metadata of one connection, loaded in a single
// read-only transaction so all parts are consistent with each other.
type Snapshot struct {
	Schemas       []Schema
	Tables        []TableDefinition // sorted by schema, then name
	Relationships []Relationship
	LoadedAt      time.Time
}
