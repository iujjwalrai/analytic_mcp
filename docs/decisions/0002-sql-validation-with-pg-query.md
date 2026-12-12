# 0002. Validate SQL with Postgres's own parser

Status: accepted

## Context

Agents write arbitrary SQL. Regex or keyword filters are bypassable (comments, casing, CTEs, functions with side effects).

## Decision

Parse every statement with `pg_query_go` (libpg_query, the real Postgres parser). Accept exactly one `SelectStmt`, or `ExplainStmt` without `ANALYZE` wrapping one, and walk the whole AST to reject `SELECT INTO`, row locks, data-modifying CTEs, system schemas, and any function, operator or TABLESAMPLE method that is not on an allowlist of built-ins (see [0014](0014-function-allowlist.md), which replaced the original deny list). Keep defence in depth: a read-only transaction, `statement_timeout`, cursor-based row and byte caps, a per-connection concurrency cap, and a read-only database role.

## Consequences

Builds need cgo and a C compiler, and the first build takes about a minute. A function an agent needs but the allowlist lacks is rejected until it is added; the read-only transaction catches writes the validator misses.
