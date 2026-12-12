package mcptransport

import (
	"context"

	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/query"
	"analytic_mcp/internal/schema"
)

// Tool inputs. Fields without omitempty are required by the generated JSON Schema.

// ListConnectionsInput takes no arguments.
type ListConnectionsInput struct{}

// ConnectionInput names a connection.
type ConnectionInput struct {
	ConnectionID string `json:"connection_id,omitempty" jsonschema:"Connection id from list_connections. May be omitted when the key is pinned to a single connection."`
}

// ListTablesInput optionally narrows to one schema.
type ListTablesInput struct {
	ConnectionID string `json:"connection_id,omitempty" jsonschema:"Connection id from list_connections. May be omitted when the key is pinned to a single connection."`
	Schema       string `json:"schema,omitempty" jsonschema:"Only list tables in this schema. Omit for all visible schemas."`
}

// DescribeTableInput names one table.
type DescribeTableInput struct {
	ConnectionID string `json:"connection_id,omitempty" jsonschema:"Connection id from list_connections. May be omitted when the key is pinned to a single connection."`
	Schema       string `json:"schema,omitempty" jsonschema:"Schema of the table. Defaults to public."`
	Table        string `json:"table" jsonschema:"Table or view name, exactly as returned by list_tables."`
}

// ExecuteSQLInput is one query with optional bind parameters.
type ExecuteSQLInput struct {
	ConnectionID string `json:"connection_id,omitempty" jsonschema:"Connection id from list_connections. May be omitted when the key is pinned to a single connection."`
	Query        string `json:"query" jsonschema:"A single PostgreSQL SELECT statement (or EXPLAIN without ANALYZE). Use $1, $2, ... for values."`
	Params       []any  `json:"params,omitempty" jsonschema:"Values for $1, $2, ... in order: strings, numbers, booleans or null."`
}

// Tool outputs. Lists are wrapped in objects because structured output must be an object.

// ConnectionInfo is what an agent sees about a connection: no host, user or secrets.
type ConnectionInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Engine   string `json:"engine"`
	Database string `json:"database"`
}

// ListConnectionsOutput lists usable connections.
type ListConnectionsOutput struct {
	Connections []ConnectionInfo `json:"connections"`
}

// ListSchemasOutput lists schemas.
type ListSchemasOutput struct {
	Schemas []schema.Schema `json:"schemas"`
}

// ListTablesOutput lists tables.
type ListTablesOutput struct {
	Tables []schema.Table `json:"tables"`
}

// TableDescription is describe_table's output.
type TableDescription struct {
	Schema        string              `json:"schema"`
	Name          string              `json:"name"`
	Kind          schema.TableKind    `json:"kind"`
	EstimatedRows int64               `json:"estimated_rows"`
	Description   string              `json:"description,omitempty"`
	Columns       []schema.Column     `json:"columns"`
	PrimaryKey    []string            `json:"primary_key"`
	ForeignKeys   []schema.ForeignKey `json:"foreign_keys"`
	Indexes       []schema.Index      `json:"indexes"`
}

// RelationshipsOutput lists foreign key edges.
type RelationshipsOutput struct {
	Relationships []schema.Relationship `json:"relationships"`
}

func (t *toolset) listConnections(ctx context.Context, p auth.Principal, _ *ListConnectionsInput) (ListConnectionsOutput, string, error) {
	all, err := t.d.Connections.List(ctx, p.OrganizationID)
	if err != nil {
		return ListConnectionsOutput{}, "", err
	}
	out := ListConnectionsOutput{Connections: []ConnectionInfo{}}
	for _, c := range all {
		if c.Status != connections.StatusActive || (p.ConnectionID != "" && c.ID != p.ConnectionID) {
			continue
		}
		out.Connections = append(out.Connections, ConnectionInfo{ID: c.ID, Name: c.Name, Engine: string(c.Engine), Database: c.Database})
	}
	return out, "", nil
}

func (t *toolset) listSchemas(ctx context.Context, p auth.Principal, in *ConnectionInput) (ListSchemasOutput, string, error) {
	s, err := t.d.Schema.ListSchemas(ctx, p.OrganizationID, in.ConnectionID)
	return ListSchemasOutput{Schemas: s}, "", err
}

func (t *toolset) listTables(ctx context.Context, p auth.Principal, in *ListTablesInput) (ListTablesOutput, string, error) {
	tables, err := t.d.Schema.ListTables(ctx, p.OrganizationID, in.ConnectionID, in.Schema)
	return ListTablesOutput{Tables: tables}, "", err
}

func (t *toolset) describeTable(ctx context.Context, p auth.Principal, in *DescribeTableInput) (TableDescription, string, error) {
	def, err := t.d.Schema.DescribeTable(ctx, p.OrganizationID, in.ConnectionID, in.Schema, in.Table)
	if err != nil {
		return TableDescription{}, "", err
	}
	return TableDescription{
		Schema: def.Schema, Name: def.Name, Kind: def.Kind, EstimatedRows: def.EstimatedRows, Description: def.Description,
		Columns: def.Columns, PrimaryKey: def.PrimaryKey, ForeignKeys: def.ForeignKeys, Indexes: def.Indexes,
	}, "", nil
}

func (t *toolset) getRelationships(ctx context.Context, p auth.Principal, in *ConnectionInput) (RelationshipsOutput, string, error) {
	rels, err := t.d.Schema.GetRelationships(ctx, p.OrganizationID, in.ConnectionID)
	return RelationshipsOutput{Relationships: rels}, "", err
}

func (t *toolset) executeSQL(ctx context.Context, p auth.Principal, in *ExecuteSQLInput) (query.Result, string, error) {
	res, v, err := t.d.Executor.Execute(ctx, p.OrganizationID, in.ConnectionID, in.Query, in.Params)
	if err != nil {
		return query.Result{}, v.Fingerprint, err
	}
	return *res, v.Fingerprint, nil
}
