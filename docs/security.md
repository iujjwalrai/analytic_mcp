# Security

analytic_mcp sits between untrusted agents and customer databases, so it fails closed:
if authentication, network checks or SQL validation fail, nothing executes. Each control
below has at least one test proving the hostile case is rejected.

## Threat model

| Threat | Controls |
|---|---|
| Agent writes or destroys data | AST validator, read-only transaction, read-only DB role (recommended) |
| Agent exhausts the database | statement timeout, cursor with row and byte caps, per-connection concurrency cap, per-key rate limit |
| Agent reads another tenant's data | org-scoped queries everywhere, ownership re-checked per call, pinned keys |
| Agent or operator reaches internal services (SSRF) | netguard at registration and on every dial |
| Stolen platform database | passwords sealed with AES-256-GCM, keys stored as SHA-256 hashes only |
| Secrets in logs or errors | no DSNs, keys, passwords, params or rows logged; stable error codes only |
| Prompt injection through data | server instructions and tool descriptions label database content as untrusted |
| Oversized or malformed requests | body caps (64 KiB API, 1 MiB MCP), strict JSON decoding, schema validation of tool args |

## Authentication and authorization

- **Keys:** `amcp_admin_` and `amcp_agent_` keys are generated from 32 random bytes and
  shown once. Only their SHA-256 hash is stored. Malformed, unknown, revoked and expired
  keys all return the same `unauthorized` error.
- **Admin keys** reach only `/api/v1`, and only their own organization's resources.
- **Agent keys** reach only `/mcp` (and `mcp-stdio`). Each carries:
  - scopes: `schema:read`, `query:execute`
  - an expiry: 90 days by default, at most 365
  - optionally, one pinned connection
- **Revocation** takes effect on the next request on every replica. Over stdio the key is
  re-checked on every tool call.
- **Cross-tenant access:** another organization's connection or credential returns
  `*_not_found`, never "forbidden", so its existence is not revealed.

## SQL safety

These layers stack, so a gap in one is caught by the next.

1. **Parser:** `pg_query_go` uses Postgres's real parser. The query must be exactly one
   statement: a `SELECT`, or `EXPLAIN` of one without `ANALYZE`.
2. **AST walk:** these are rejected anywhere in the tree, including subqueries and CTEs:
   - `SELECT INTO` and `FOR UPDATE/SHARE`
   - data-modifying CTEs
   - the `pg_catalog`, `information_schema`, `pg_toast` and `pg_temp` schemas, and
     unqualified `pg_*` relations
   - any function, operator or `TABLESAMPLE` method that is not on the allowlist in
     `internal/query/allowlist.go`. Only built-ins are listed, and only ones that cannot
     run SQL passed as a string (`ts_stat`, `query_to_xml`), sleep, take locks, signal
     other sessions, read files, settings or other sessions' activity, or reveal server
     details. Functions and operators created in the customer database are rejected, and
     so is any name qualified with a schema other than `pg_catalog`
     ([ADR 0014](decisions/0014-function-allowlist.md)).
3. **Read-only transaction:** `BEGIN READ ONLY`. A write that slips past the validator
   fails with SQLSTATE 25006.
4. **Limits:**
   - before a query runs, `EXPLAIN (FORMAT JSON)` gives the planner's cost estimate, and
     a query estimated above `AMCP_QUERY_MAX_COST` is refused without running. Estimates
     can be wrong, so the timeout below stays the real bound
   - `statement_timeout`, plus a context deadline one second longer
   - results streamed through a cursor and cut at `AMCP_QUERY_MAX_ROWS` or
     `AMCP_QUERY_MAX_BYTES`, with `truncated` set
   - at most `AMCP_QUERY_MAX_CONCURRENT` queries per connection
   - any single message from the customer database over 8 MiB, such as one huge row, is
     refused before it is read into memory, and the connection is discarded
   - after each query, session-level advisory locks are released on the same connection
     (the rollback does not release them); if that fails, the connection is closed
5. **Protocol:** agent SQL is sent with the extended protocol in describe-exec mode,
   never through the statement cache. Values travel as bind parameters.
6. **Database role:** register customer databases with a role that has only `SELECT` on
   what agents may see (see `amcp_reader` in `tests/fixtures/sample.sql`). Objects the
   role cannot use are also hidden by the schema tools.

   The validator cannot see inside objects that already exist in the customer
   database: views, foreign tables (`postgres_fdw`), user-defined casts, and overloads of
   an allowed name created in another schema on the search path. What the role is
   granted decides what these can reach, so also revoke the default `EXECUTE` on
   functions and `CONNECT` on other databases:

   ```sql
   REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA public FROM PUBLIC;
   REVOKE CONNECT ON DATABASE other_db FROM PUBLIC;
   ```

## Network (SSRF)

Database hosts are resolved, and every address must pass `connections.Guard`. The check
runs when a connection is registered and again in `net.Dialer.Control` on every dial,
which defeats DNS rebinding.

Always blocked:
- unspecified, `0.0.0.0/8`, broadcast and multicast
- link-local `169.254.0.0/16` (including the `169.254.169.254` metadata service) and
  `fe80::/10`
- site-local `fec0::/10`
- known cloud metadata addresses (`fd00:ec2::254`, `100.100.100.200`)
- CGNAT `100.64.0.0/10`
- IPv4 addresses embedded in NAT64 (`64:ff9b::/96`) and 6to4 (`2002::/16`), which are
  checked as the embedded IPv4 address

Loopback is allowed only with `AMCP_ALLOW_LOOPBACK=true`. Private ranges (RFC 1918,
`fc00::/7`) are allowed only with `AMCP_ALLOW_PRIVATE_NETWORKS=true`.

## Secrets at rest

- **Passwords** are sealed with AES-256-GCM as `version | key id | nonce | ciphertext`.
  The connection id is the additional authenticated data, so a sealed password copied to
  another row will not decrypt.
- **The encryption key** comes from `AMCP_ENCRYPTION_KEY`: 32 bytes, base64. The process
  refuses to start without it.

## Logging and errors

- **Never logged:** DSNs, passwords, API keys, `Authorization` headers, SQL parameters
  and result rows. `Config.String()` redacts secrets.
- **Request logs** record method, path, status, duration and request id only.
- **Audit events** record org, connection, actor, event type, query fingerprint,
  duration, status and error code. They never record SQL text, params or rows.
- **Errors** to clients are stable codes with fixed messages. Postgres errors about the
  agent's own SQL (for example an unknown column) are returned with their SQLSTATE and
  position. Connection errors are reduced to `database_unreachable` or
  `database_auth_failed`.
- **Failed audit writes** are logged in full and do not fail the request. This was an
  explicit decision: the log line is written before the insert.

## Container

The runtime image is `distroless/base-debian12:nonroot`: no shell and no package
manager, running as uid 65532. Compose runs it with a read-only root filesystem,
`no-new-privileges` and every capability dropped.

## Known gaps

- Rate limits and concurrency caps are per replica, held in memory.
- There is no OAuth (the MCP authorization spec). Agents use static bearer keys.
- There is one encryption key, with no KMS envelope encryption. The key id in the
  ciphertext leaves room for rotation.
- `ssl_mode=require` encrypts without verifying the certificate. Use `verify-full` for
  databases reached over untrusted networks.
- Row-level security and column masking are left to the customer's database role.
