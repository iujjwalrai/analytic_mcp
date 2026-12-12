# 0003. Platform database with per-organization admin keys

Status: accepted

## Context

Connections, credentials and audit events must survive restarts and be scoped per tenant. There is no user login in the sprint.

## Decision

Store all metadata in a platform Postgres. `analytic-mcp admin create-org` creates an organization and prints one admin key (stored as a SHA-256 hash); the management API authenticates with it and is scoped to that organization.

## Consequences

Simple to operate and test. Human login, roles and admin key rotation are left for later; the `users` and `organization_members` tables are reserved for it.
