# 0002. Validate SQL with Postgres's own parser

Status: accepted

## Context

Agents write arbitrary SQL. Regex or keyword filters are bypassable (comments, casing, CTEs, functions with side effects).

## Decision

Parse every statement with `pg_query_go` (libpg_query, the real Postgres parser). Accept exactly one `SelectStmt`, or `ExplainStmt` without `ANALYZE` wrapping one, and walk the whole AST to reject `SELECT INTO`, row locks, data-modifying CTEs, system schemas and a deny list of side-effecting functions. Keep defence in depth: a read-only transaction, `statement_timeout`, cursor-based row and byte caps, a per-connection concurrency cap, and a read-only database role.

## Consequences

Builds need cgo and a C compiler, and the first build takes about a minute. The deny list must be kept current with new Postgres functions; the read-only transaction catches writes the list misses.
