# 0001. Go modular monolith

Status: accepted

## Context

The sprint needs one deployable that serves an HTTP management API, an MCP endpoint and a stdio mode, and must be easy to run locally.

## Decision

Build one Go binary (`analytic-mcp`) with subcommands, split into `internal/` packages with one-way dependencies. Transports never run SQL; services own the rules; only the connection manager talks to customer databases. Dependencies are wired explicitly in `main`.

## Consequences

One image and one process to operate. Package boundaries keep a later split possible (for example a separate query worker). The in-memory caches make per-replica limits multiply with replicas (see 0012).
