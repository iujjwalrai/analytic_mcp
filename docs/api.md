# API reference

There are two surfaces:
- the **management API** (`/api/v1`, for operators, authenticated with an org admin key)
- the **MCP endpoint** (`/mcp`, for agents, authenticated with an agent key)

The machine-readable version of the management API is [openapi.yaml](openapi.yaml).

## Errors

Every error body has the same shape:

```json
{"error": {"code": "connection_not_found", "message": "connection not found"}}
```

`database_error` also carries `position`, a 1-based offset into the submitted SQL.

| Code | HTTP | Meaning |
|---|---|---|
| `invalid_request` | 400 | body missing, not JSON, wrong field type, or unknown field |
| `validation_failed` | 400 | a field value is invalid; the message names the field |
| `unauthorized` | 401 | key missing, malformed, unknown, revoked or expired |
| `forbidden` | 403 | agent key lacks the tool's scope |
| `connection_not_found` | 404 | unknown, revoked, or another organization's connection |
| `credential_not_found` | 404 | unknown, already revoked, or another organization's credential |
| `schema_not_found`, `table_not_found` | 404 | not visible to the connection's role |
| `duplicate_name` | 409 | a connection with that name exists in the organization |
| `body_too_large` | 413 | body over 64 KiB (API) or 1 MiB (MCP) |
| `destination_blocked` | 422 | the host resolves to a blocked address |
| `database_auth_failed` | 422 | the database rejected the username or password |
| `database_rejected` | 422 | the database refused the connection (for example a missing database or TLS mismatch) |
| `database_unreachable` | 422 | nothing answered at host:port in time |
| `rate_limited` | 429 | too many requests for this key; see `Retry-After` |
| `busy` | 429 | the connection's concurrent query limit is reached |
| `query_rejected` | 400 | the SQL failed validation; the message says why |
| `database_error` | 422 | Postgres rejected the agent's SQL (SQLSTATE in the message) |
| `introspection_failed` | 502 | schema metadata could not be loaded |
| `database_unavailable` | 503 | the database stopped answering mid-request |
| `query_timeout` | 504 | the statement exceeded `AMCP_QUERY_TIMEOUT` |
| `internal_error` | 500 | anything else; details are only in the server log |

MCP tools return the same body as the text content of a tool result with `isError: true`.
On `/mcp`, the HTTP status is only used for failures before the MCP layer: 401, 413 and
429.

## Management API

All routes need `Authorization: Bearer amcp_admin_...`. Request bodies are JSON, at most
64 KiB, and unknown fields are rejected. Every change writes an audit event with
`actor_type: "admin"`.

### Connections

**`POST /api/v1/connections`** registers a database. The connection is tested before it
is saved, and any failure saves nothing.

```json
{"name": "shop", "host": "db.example.com", "port": 5432, "database": "shop",
 "username": "amcp_reader", "password": "...", "ssl_mode": "require"}
```

`ssl_mode` is `disable`, `require` (the default) or `verify-full`. The response is
`201` with the connection. The password is never returned:

```json
{"id": "…", "name": "shop", "engine": "postgres", "host": "db.example.com", "port": 5432,
 "database": "shop", "username": "amcp_reader", "ssl_mode": "require", "status": "active",
 "created_at": "…", "updated_at": "…"}
```

Other connection routes:

| Route | Returns |
|---|---|
| `GET /api/v1/connections` | `{"connections": [...]}`, including revoked ones |
| `GET /api/v1/connections/{id}` | one connection |
| `POST /api/v1/connections/{id}/test` | `{"status": "ok"}`, or a `database_*` error |
| `POST /api/v1/connections/{id}/refresh-schema` | `{"status": "refreshed"}`; the next schema call reloads |
| `DELETE /api/v1/connections/{id}` | `204`; it closes the pool and drops the cached schema, and agents get `connection_not_found` from then on |

### Agent credentials

**`POST /api/v1/credentials`** issues an agent key.

```json
{"name": "claude-code", "connection_id": "…", "scopes": ["schema:read"], "expires_in_days": 30}
```

Only `name` is required. The defaults are:
- every scope
- every connection of the organization
- an expiry of 90 days (`expires_in_days` must be 1–365)

The response is `201` with `Cache-Control: no-store`, and the key appears only here:

```json
{"id": "…", "organization_id": "…", "connection_id": "…", "name": "claude-code",
 "scopes": ["schema:read"], "created_at": "…", "expires_at": "…", "key": "amcp_agent_…"}
```

Other credential routes:

| Route | Returns |
|---|---|
| `GET /api/v1/credentials` | `{"credentials": [...]}`, without keys or hashes, including revoked ones, with `last_used_at` |
| `DELETE /api/v1/credentials/{id}` | `204`; the key is refused from the next request |

### Audit events

**`GET /api/v1/audit-events?limit=100`** returns `{"audit_events": [...]}`, newest first.
`limit` is 1–500 and defaults to 100.

```json
{"id": "…", "organization_id": "…", "connection_id": "…", "actor_type": "agent",
 "actor_id": "<credential id>", "event_type": "tool.execute_sql",
 "query_fingerprint": "e2128a2d99e155a9", "execution_time_ms": 12,
 "status": "success", "created_at": "…"}
```

- `event_type` is one of:
  - `tool.<name>` (agent calls)
  - `connection.register`, `connection.test`, `connection.refresh_schema`,
    `connection.revoke`
  - `credential.create`, `credential.revoke`
- `status` is `success`, `rejected` (refused before touching the database) or `error`,
  with `error_code` set when it is not `success`.

### Health

- `GET /healthz` returns `200 {"status":"ok"}` while the process runs.
- `GET /readyz` returns `200 {"status":"ready"}`, or `503` when the platform database
  does not answer within 2 seconds.

## MCP

**Endpoint:** `POST /mcp`, using stateless Streamable HTTP with
`Authorization: Bearer amcp_agent_...`. Each request is authenticated on its own; there
are no session ids. **Over stdio:** `analytic-mcp mcp-stdio`, with `AMCP_AGENT_KEY` set.

All six tools are annotated `readOnlyHint: true`. `connection_id` may be left out when
the key is pinned to one connection; for any other key it is required.

| Tool | Scope | Arguments | Structured result |
|---|---|---|---|
| `list_connections` | `schema:read` | none | `{"connections": [{"id","name","engine","database"}]}` |
| `list_schemas` | `schema:read` | `connection_id` | `{"schemas": [{"name","description"}]}` |
| `list_tables` | `schema:read` | `connection_id`, `schema`? | `{"tables": [{"schema","name","kind","estimated_rows","description"}]}` |
| `describe_table` | `schema:read` | `connection_id`, `schema`? (default `public`), `table` | `{"schema","name","kind","estimated_rows","description","columns":[{"name","type","nullable","default","description"}],"primary_key":[],"foreign_keys":[{"name","columns","referenced_schema","referenced_table","referenced_columns"}],"indexes":[{"name","columns","unique","primary","method"}]}` |
| `get_relationships` | `schema:read` | `connection_id` | `{"relationships": [{"name","from_schema","from_table","from_columns","to_schema","to_table","to_columns"}]}` |
| `execute_sql` | `query:execute` | `connection_id`, `query`, `params`? | `{"columns":[],"rows":[[]],"row_count","execution_time_ms","truncated","truncated_reason"?}` |

Column notes:
- `kind` is `table`, `view`, `materialized_view`, `partitioned_table` or
  `foreign_table`.
- `estimated_rows` comes from planner statistics, and is `-1` when it is unknown (views,
  or a table that was never analysed).

Value encoding in `execute_sql` rows:

| Postgres type | JSON |
|---|---|
| integer types | number |
| `numeric` | string, exact (`"61459.00"`) |
| `real`, `double precision` | number; `NaN` and `±Infinity` as strings |
| `boolean` | boolean |
| `date` | `"2026-11-05"` |
| `timestamptz` | RFC 3339 with offset (`"2026-11-05T10:00:00Z"`) |
| `timestamp` | no offset (`"2026-11-05T10:00:00"`) |
| `json`, `jsonb` | embedded JSON |
| `bytea` | base64 string |
| arrays, `interval` | Postgres text form (`"{1,2}"`, `"1 day"`) |
| `uuid`, `text`, everything else | string |
| `NULL` | `null` |

`truncated_reason` is `max_rows` or `max_bytes`. The agent can narrow the query, or
aggregate, and try again.
