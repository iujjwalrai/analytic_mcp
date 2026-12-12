# 0006. SHA-256 for API key hashes

Status: accepted

## Context

Admin and agent keys must not be stored in plaintext, and every request looks one up.

## Decision

Keys are 32 random bytes (base62) with a kind prefix. Store only `SHA-256(key)` and look it up by hash.

## Consequences

With 256 bits of entropy, a slow password hash adds latency without adding security. Lookups are a single indexed query.
