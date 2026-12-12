# 0010. Stateless Streamable HTTP, JSON tool errors, optional connection for pinned keys

Status: accepted

## Context

Agents connect over the network, often through load balancers, and need errors they can act on.

## Decision

Serve MCP with the official Go SDK in stateless mode: each request is authenticated on its own, and there are no session ids. Tool errors are returned as tool results with `isError` and a JSON body `{"error":{"code","message"}}` with stable codes. A key pinned to one connection may omit `connection_id`; any other id returns `connection_not_found`.

## Consequences

Works across replicas with no sticky sessions. Server-to-client requests are not available, and no tool needs them.
