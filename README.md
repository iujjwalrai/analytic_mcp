# analytic_mcp

analytic_mcp lets AI agents (Claude Code, Cursor, any MCP client) query your PostgreSQL
databases safely over the [Model Context Protocol](https://modelcontextprotocol.io).

You register a database and issue a scoped agent key. The agent then discovers the
schema and runs SQL through six MCP tools. Every statement is parsed by Postgres's own
parser and must be a single `SELECT`. It runs in a read-only transaction with time, row,
size and concurrency limits, and is recorded in an audit log.

There is no LLM inside. The agent writes the SQL; analytic_mcp validates, executes and
audits it.

```
agent ──MCP──> /mcp ──> auth + rate limit ──> schema / query services ──> your Postgres
admin ──HTTP─> /api/v1 ─┘                              └──> audit, platform Postgres
```

## Quick start (Docker)

Needs Docker with Compose v2.

```sh
cp .env.example .env
# set AMCP_ENCRYPTION_KEY in .env to the output of: openssl rand -base64 32

make compose-up                                        # platform-db, sample-db, app on 127.0.0.1:8080
docker compose run --rm app admin create-org --name Acme
```

`create-org` prints an **admin key** (`amcp_admin_...`). It is shown only once, so store
it. Then register the bundled sample database and issue an agent key:

```sh
ADMIN=amcp_admin_...

curl -s -X POST localhost:8080/api/v1/connections \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name":"shop","host":"sample-db","port":5432,"database":"shop",
       "username":"amcp_reader","password":"amcp_reader_dev","ssl_mode":"disable"}'

curl -s -X POST localhost:8080/api/v1/credentials \
  -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name":"claude-code"}'
```

The second response contains `"key": "amcp_agent_..."`, which is also shown only once.
By default a key has both scopes and expires in 90 days. To limit a key, pass
`connection_id`, `scopes` or `expires_in_days`.

## Connect an agent

**Claude Code** (Streamable HTTP):

```sh
claude mcp add --transport http analytic_mcp http://localhost:8080/mcp \
  --header "Authorization: Bearer amcp_agent_..."
```

Then ask something like *"What were the top 5 products by revenue in November?"*

**Cursor**, or any client that takes a JSON config:

```json
{
  "mcpServers": {
    "analytic_mcp": {
      "url": "http://localhost:8080/mcp",
      "headers": { "Authorization": "Bearer amcp_agent_..." }
    }
  }
}
```

**stdio** is for local clients that start the server themselves. It needs the binary and
access to the platform database:

```json
{
  "mcpServers": {
    "analytic_mcp": {
      "command": "/path/to/analytic-mcp",
      "args": ["mcp-stdio"],
      "env": {
        "AMCP_AGENT_KEY": "amcp_agent_...",
        "AMCP_PLATFORM_DSN": "postgres://amcp:amcp_dev@127.0.0.1:55432/amcp_platform?sslmode=disable",
        "AMCP_ENCRYPTION_KEY": "..."
      }
    }
  }
}
```

## MCP tools

| Tool | Scope | What it returns |
|---|---|---|
| `list_connections` | `schema:read` | the connections this key may use (no hosts or credentials) |
| `list_schemas` | `schema:read` | visible schemas: system schemas and ones the DB role cannot use are hidden |
| `list_tables` | `schema:read` | tables and views, with kind, estimated rows and comments |
| `describe_table` | `schema:read` | columns with exact Postgres types, primary key, foreign keys, indexes |
| `get_relationships` | `schema:read` | every foreign key edge, for planning joins |
| `execute_sql` | `query:execute` | `columns`, `rows`, `row_count`, `truncated`, `execution_time_ms` |

All tools are annotated read-only. A key pinned to one connection can leave out
`connection_id`. Errors come back as a tool error with a stable code:

```json
{"error":{"code":"query_rejected","message":"only SELECT statements are allowed, got DELETE"}}
```

## Management API

Every route sits under `/api/v1` and authenticates with `Authorization: Bearer amcp_admin_...`.
See [docs/api.md](docs/api.md) and [docs/openapi.yaml](docs/openapi.yaml).

| Method | Path | |
|---|---|---|
| `POST` | `/connections` | register a database (tested before it is saved) |
| `GET` | `/connections`, `/connections/{id}` | list or read connections |
| `POST` | `/connections/{id}/test` | check the database is reachable now |
| `POST` | `/connections/{id}/refresh-schema` | drop the cached schema |
| `DELETE` | `/connections/{id}` | revoke a connection |
| `POST` / `GET` | `/credentials` | issue or list agent keys |
| `DELETE` | `/credentials/{id}` | revoke an agent key |
| `GET` | `/audit-events?limit=N` | newest audit events first |

`GET /healthz` is the liveness check. `GET /readyz` also pings the platform database.

## Configuration

All settings come from `AMCP_*` environment variables. `make` loads `.env`.

| Variable | Default | |
|---|---|---|
| `AMCP_PLATFORM_DSN` | required | platform Postgres |
| `AMCP_ENCRYPTION_KEY` | required | 32 bytes, base64; encrypts customer DB passwords |
| `AMCP_HTTP_ADDR` | `:8080` | listen address |
| `AMCP_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `AMCP_SHUTDOWN_TIMEOUT` | `10s` | graceful shutdown limit |
| `AMCP_ALLOW_PRIVATE_NETWORKS` | `false` | allow RFC 1918 / ULA database hosts |
| `AMCP_ALLOW_LOOPBACK` | `false` | allow `127.0.0.0/8` and `::1` (local development only) |
| `AMCP_POOL_MAX_OPEN_CONNS` / `_MAX_IDLE_CONNS` | `5` / `2` | per customer connection |
| `AMCP_POOL_CONN_LIFETIME` | `30m` | |
| `AMCP_CONNECT_TIMEOUT` | `5s` | |
| `AMCP_SCHEMA_CACHE_TTL` | `5m` | schema metadata cache per connection |
| `AMCP_QUERY_TIMEOUT` | `5s` | per statement |
| `AMCP_QUERY_MAX_ROWS` | `1000` | rows returned before `truncated` |
| `AMCP_QUERY_MAX_BYTES` | `2097152` | JSON bytes of rows before `truncated` |
| `AMCP_QUERY_MAX_CONCURRENT` | `5` | per connection, per replica |
| `AMCP_QUERY_MAX_COST` | `1000000` | planner cost estimate above which a query is refused before it runs; `0` turns it off |
| `AMCP_RATE_LIMIT_PER_MINUTE` / `_BURST` | `120` / `20` | per API key, per replica |
| `AMCP_AGENT_KEY` | | `mcp-stdio` only |

## Development

Needs Go 1.27 with cgo and a C compiler (the SQL parser is compiled from C), plus Docker.

```sh
make up                 # platform-db on 55432, sample-db on 55433
make run                # migrations, then serve on :8080
make test               # unit tests
make test-integration   # adds testcontainers suites and the end-to-end test
make test-race vet lint
```

## Further reading

- [docs/architecture.md](docs/architecture.md): packages, request flows, data model
- [docs/security.md](docs/security.md): threat model and every control
- [docs/api.md](docs/api.md): management API and MCP tool reference
- [docs/decisions/](docs/decisions/): why it is built this way
