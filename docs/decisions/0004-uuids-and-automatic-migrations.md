# 0004. UUID ids and migrations on start

Status: accepted

## Context

Ids appear in URLs and MCP arguments, and the platform schema must be current before serving.

## Decision

Use UUIDs for every id, and validate them before querying so malformed ids return `not_found`. `serve` and `admin create-org` apply embedded goose migrations under a Postgres advisory lock; `migrate` does only that.

## Consequences

Ids are not guessable or enumerable. Several replicas can start at once safely. Destructive migrations will need a separate, deliberate step.
