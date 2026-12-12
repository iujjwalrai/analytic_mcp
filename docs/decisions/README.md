# Decision records

Short records of the decisions behind analytic_mcp. Each one gives the context, the decision and its consequences.

| # | Decision |
|---|---|
| 0001 | [Go modular monolith](0001-go-modular-monolith.md) |
| 0002 | [Validate SQL with Postgres's own parser](0002-sql-validation-with-pg-query.md) |
| 0003 | [Platform database with per-organization admin keys](0003-platform-database-and-admin-keys.md) |
| 0004 | [UUID ids and migrations on start](0004-uuids-and-automatic-migrations.md) |
| 0005 | [Versioned AES-256-GCM sealing with the connection id as AAD](0005-sealed-customer-passwords.md) |
| 0006 | [SHA-256 for API key hashes](0006-sha256-api-key-hashing.md) |
| 0007 | [Network guard at registration and on every dial](0007-ssrf-network-guard.md) |
| 0008 | [Hide what the role cannot use, cache per connection](0008-schema-visibility-and-cache.md) |
| 0009 | [JSON-safe values with exact numerics as strings](0009-result-encoding.md) |
| 0010 | [Stateless Streamable HTTP, JSON tool errors, optional connection for pinned keys](0010-mcp-transport-and-errors.md) |
| 0011 | [A failed audit write does not fail the request](0011-audit-log-and-continue.md) |
| 0012 | [In-memory token bucket per API key](0012-per-key-rate-limiting.md) |
| 0013 | [Distroless, non-root runtime image](0013-distroless-runtime-image.md) |
| 0014 | [Allow only listed built-in functions and operators](0014-function-allowlist.md) |
