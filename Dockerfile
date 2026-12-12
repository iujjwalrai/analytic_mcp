# syntax=docker/dockerfile:1

# Build stage. pg_query_go compiles Postgres's parser from C, so cgo and gcc are needed;
# the bookworm image ships both.
FROM golang:1.27-bookworm AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/analytic-mcp ./cmd/analytic-mcp

# Runtime stage: glibc and CA certificates only, no shell or package manager,
# running as the unprivileged "nonroot" user (uid 65532).
FROM gcr.io/distroless/base-debian12:nonroot
COPY --from=build /out/analytic-mcp /usr/local/bin/analytic-mcp
USER nonroot:nonroot
EXPOSE 8080
ENV AMCP_HTTP_ADDR=:8080
ENTRYPOINT ["/usr/local/bin/analytic-mcp"]
CMD ["serve"]
