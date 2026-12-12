# 0014. Allow only listed built-in functions and operators

Status: accepted

## Context

The validator originally rejected a deny list of dangerous functions. A deny list misses what it does not name:
- `ts_stat` and `ts_rewrite` run SQL passed as a string, so a denied function hidden in that string ran anyway. That allowed sleeping, reading system catalogs (including the names of every database in the cluster) and taking session-level advisory locks that outlived the query.
- Functions such as `pg_stat_get_activity`, `inet_server_addr` and `version` revealed sessions and server details.
- Functions and operators created in the customer database could do anything their definitions allow.

## Decision

Allow only names on a fixed list of built-ins in `internal/query/allowlist.go`: functions (aggregates, window, math, string, date and time, JSON, arrays, ranges, full-text search without `ts_stat` and `ts_rewrite`, cast-style calls), operators, and the `bernoulli` and `system` TABLESAMPLE methods. Everything else is rejected. Names must be unqualified or qualified with `pg_catalog`, and are matched exactly, so a quoted name with capitals is a different function.

## Consequences

An unknown name can never run, whatever it does. A legitimate function the list lacks, for example from an extension such as PostGIS, is rejected until it is added. The validator still cannot see inside views, foreign tables, user-defined casts, or an overload of an allowed name created in another schema; the database role's grants govern those.
