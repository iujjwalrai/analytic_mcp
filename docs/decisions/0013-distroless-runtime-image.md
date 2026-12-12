# 0013. Distroless, non-root runtime image

Status: accepted

## Context

The binary needs glibc because of cgo. The container should expose as little as possible.

## Decision

Build in `golang:1.27-bookworm` (with gcc) and run in `gcr.io/distroless/base-debian12:nonroot`: glibc and CA certificates, no shell or package manager, uid 65532. Compose adds a read-only root filesystem, `no-new-privileges` and drops all capabilities.

## Consequences

A small attack surface (the image is about 69 MB, mostly the parser). There is no shell for debugging inside the container; use logs, `/readyz` and the CLI subcommands instead.
