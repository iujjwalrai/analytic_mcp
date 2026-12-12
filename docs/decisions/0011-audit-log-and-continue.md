# 0011. A failed audit write does not fail the request

Status: accepted

## Context

Audit events go to the platform database. If they had to be written before answering, a platform database outage would stop every agent.

## Decision

Write each audit event to the structured log first, then insert it. A failed insert is logged and the request continues.

## Consequences

Availability is kept, and the log stays a complete trail. Strict compliance setups may later want fail-closed auditing as an option.
