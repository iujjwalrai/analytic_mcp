# 0012. In-memory token bucket per API key

Status: accepted

## Context

Hosted MCP endpoints need protection from a runaway or abusive agent, beyond the per-connection query cap.

## Decision

Keep a token bucket per admin or agent key (`AMCP_RATE_LIMIT_PER_MINUTE` 120, burst 20), checked after authentication and before any work. Over the limit returns 429 with `Retry-After`. Idle buckets are swept.

## Consequences

No extra infrastructure is needed. Limits are per replica, so N replicas allow N times the rate; a shared store (for example Redis) would be needed for global limits.
