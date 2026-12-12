# 0009. JSON-safe values with exact numerics as strings

Status: accepted

## Context

Agents compute with returned values, and JSON numbers lose precision beyond 53 bits.

## Decision

Return integers as numbers, `numeric` as strings, non-finite floats as strings, `bytea` as base64, `json`/`jsonb` embedded, and timestamps in RFC 3339. Fetch through a server-side cursor and stop at the row or byte limit, marking the result `truncated` with a reason.

## Consequences

No silent precision loss, and memory stays bounded however large the result set is. Agents must parse numeric strings.
