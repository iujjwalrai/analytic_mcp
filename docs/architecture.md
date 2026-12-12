# Architecture

analytic_mcp is a Go modular monolith: one binary, `analytic-mcp`, and a handful of
packages with one-way dependencies. The transports (HTTP, MCP) authenticate and
translate; services own the rules; only the connection manager and the adapters behind
it talk to customer databases.

```
                       ┌──────────────────────── analytic-mcp serve ───────────────────────┐
 agent ──MCP/HTTP──▶   │ /mcp  ─▶ bearer auth ─▶ rate limit ─▶ MCP server (6 tools) ─┐     │
                       │                                                             ├─▶ schema.Service ─┐
 admin ──HTTP──────▶   │ /api/v1 ─▶ admin auth ─▶ rate limit ─▶ API handlers ────────┤                   ├─▶ connections.Manager ─▶ customer Postgres
                       │                                                             └─▶ query.Executor ─┘        (pool per connection,
 local agent ─stdio─▶  │ mcp-stdio ─▶ key re-checked per call ─▶ MCP server ───┘                            netguard on every dial)
                       │                                                                                   │
                       │ credentials / organization / audit / connections.Repository ─▶ platform Postgres │
                       └───────────────────────────────────────────────────────────────────────────────────┘
```

## Commands

| Command | What it does |
|---|---|
| `serve` | applies migrations, serves `/healthz`, `/readyz`, `/api/v1` and `/mcp`; shuts down gracefully on SIGINT/SIGTERM, then closes every customer pool |
| `mcp-stdio` | serves MCP on stdin/stdout for one agent key (`AMCP_AGENT_KEY`); logs go to stderr |
| `migrate` | applies pending platform migrations (goose, embedded, guarded by a Postgres advisory lock) |
| `admin create-org --name X` | applies migrations, creates an organization and prints its admin key once |

All dependencies are constructed in `cmd/analytic-mcp/wire.go` and passed explicitly;
there is no global mutable state.

## Packages

| Package | Responsibility |
|---|---|
| `internal/config` | loads and validates every `AMCP_*` variable; reports all problems at once; `String()` redacts secrets |
| `internal/platformdb` | opens the platform DB, runs embedded migrations |
| `internal/organization` | organizations and their admin keys (create, authenticate) |
| `internal/auth` | key format `amcp_<kind>_<base62>`, SHA-256 hashing, `Principal`, scopes |
| `internal/credentials` | agent keys: issue, list, revoke, authenticate (scopes, pinning, expiry) |
| `internal/crypto` | AES-256-GCM sealing of customer passwords (versioned, connection id as AAD) |
| `internal/connections` | connection model, org-scoped repository, service, pool manager, netguard |
| `internal/schema` | introspection through `pg_catalog` in one read-only transaction; per-connection cache |
| `internal/query` | pg_query AST validator, cursor-based executor with limits, JSON-safe result values |
| `internal/audit` | audit events: metadata only, written to the platform DB and the log |
| `internal/ratelimit` | token bucket per API key |
| `internal/transport/apierr` | one table from service errors to code, HTTP status and audit status |
| `internal/transport/http` | chi router, management API, health and readiness |
| `internal/transport/mcp` | MCP server, tool handlers, bearer middleware for `/mcp` |

## Request flows

### Agent runs a query (`execute_sql` over `/mcp`)

1. `transport/mcp.NewHTTPHandler` reads `Authorization: Bearer amcp_agent_...`.
   `credentials.Authenticate` hashes the key and looks it up. The lookup only matches a
   key that is not revoked and not expired.
2. The rate limiter takes a token from that key's bucket. If none is left, the response
   is 429 with `Retry-After`.
3. The SDK's stateless Streamable HTTP handler decodes the JSON-RPC call. It validates
   the arguments against the tool's JSON Schema, so unknown fields and wrong types are
   rejected here.
4. The `handle` wrapper:
   - checks the `query:execute` scope
   - applies connection pinning
   - calls the tool
   - writes one audit event, whatever the outcome
5. `query.Executor.Execute`:
   1. Runs `Validate`: pg_query parse, exactly one `SELECT` or `EXPLAIN` without
      `ANALYZE`, and an AST walk for forbidden nodes, schemas and functions.
   2. Binds the arguments.
   3. Calls `Manager.DB(org, conn)`, which re-reads ownership and status on every call.
   4. Acquires the per-connection semaphore. If none is free, it returns `busy`.
   5. In a read-only transaction:
      - `SET LOCAL statement_timeout` and `idle_in_transaction_session_timeout`
      - `DECLARE amcp_cursor NO SCROLL CURSOR FOR <sql>`
      - `FETCH FORWARD 100`, repeated until the row or byte limit is reached
   6. Rolls back.
6. Values are normalised to JSON-safe forms (exact numerics as strings, bytea as base64,
   timestamptz as RFC 3339) and returned as structured tool output.

### Schema tools

`schema.Service` keeps one snapshot per connection. The first caller starts a load with a
detached context and a 30-second limit; concurrent callers wait for the same load.
Failed loads are not cached. Every call, cached or not, first calls `Manager.DB`, so a
revoked connection or a foreign organization is refused even when the snapshot is warm.
`refresh-schema` and revoking a connection drop the snapshot.

### Operator registers a database (`POST /api/v1/connections`)

1. The admin key is resolved to its organization, then the request is rate limited.
2. The body is decoded: at most 64 KiB, unknown fields rejected.
3. `connections.Service.Register`:
   1. Normalises and validates the input.
   2. Runs netguard on the host's resolved addresses.
   3. Opens a probe connection with the given credentials. The same netguard check runs
      again at dial time.
   4. Seals the password with AES-GCM, with the new connection id as AAD.
   5. Inserts the row.
   Any failure saves nothing.
4. An audit event is written with the outcome.

## Data model (platform database)

| Table | Holds |
|---|---|
| `organizations` | tenants |
| `org_admin_keys` | SHA-256 hashes of admin keys, per organization |
| `users`, `organization_members` | reserved for human login (not used yet) |
| `database_connections` | host, port, database, user, ssl mode, sealed password, status; unique name per org |
| `agent_credentials` | key hash, scopes, optional pinned connection (composite FK keeps it in the same org), expiry, revocation, last use |
| `audit_events` | org, connection, actor, event type, query fingerprint, duration, status, error code |

## Error model

Services return typed errors such as `connections.ErrNotFound` or
`*query.RejectedError`. `transport/apierr.From` maps each one to:
- a stable `code`
- a client-safe `message`
- an HTTP status
- an audit status: `success`, `rejected` (refused before touching the database) or
  `error` (attempted and failed)

Anything it does not recognise becomes `internal_error` with the message
`internal error`. The detail is logged server-side.

## Scaling notes

The server is stateless apart from in-memory caches: pools, schema snapshots, rate-limit
buckets and query semaphores. Running more replicas therefore multiplies the
per-replica limits (concurrency, rate) by the replica count. Revocation takes effect on
every replica at once, because keys and connection status are re-read on each request.
