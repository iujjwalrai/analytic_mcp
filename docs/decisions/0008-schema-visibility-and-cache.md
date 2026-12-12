# 0008. Hide what the role cannot use, cache per connection

Status: accepted

## Context

Schema tools should show agents what they can query and nothing else, and introspection is too slow to repeat on every call.

## Decision

Introspect through `pg_catalog` in one read-only transaction. Hide system schemas and objects without `USAGE` or `SELECT` privilege, and drop foreign keys that point at hidden tables. Return native Postgres types, planner row estimates and comments; no view definitions. Cache one snapshot per connection for `AMCP_SCHEMA_CACHE_TTL` (5m), with a manual refresh; access is re-checked on every call even when cached.

## Consequences

Agents see an accurate, minimal schema. Changes can take up to the TTL to appear unless refreshed.
