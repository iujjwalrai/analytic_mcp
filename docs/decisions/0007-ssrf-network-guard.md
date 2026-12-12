# 0007. Network guard at registration and on every dial

Status: accepted

## Context

Registering a database makes the server connect to an operator-chosen host, which can be abused to reach internal services or cloud metadata.

## Decision

Resolve the host and check every address when registering, and again in `net.Dialer.Control` on every connection. Metadata, link-local, CGNAT and embedded-IPv4 forms are always blocked. Loopback and private ranges are separate opt-in flags (`AMCP_ALLOW_LOOPBACK`, `AMCP_ALLOW_PRIVATE_NETWORKS`).

## Consequences

DNS rebinding cannot bypass the check. Local development needs loopback enabled, and compose needs private networks enabled.
