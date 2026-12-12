# Load local settings (copy .env.example to .env) into every recipe's environment.
-include .env
export

BINARY := bin/analytic-mcp
PKG    := ./cmd/analytic-mcp

.PHONY: build run mcp-stdio migrate create-org test test-integration test-race vet fmt lint up down docker-build compose-up

build:
	go build -o $(BINARY) $(PKG)

run:
	go run $(PKG) serve

# usage: make mcp-stdio AMCP_AGENT_KEY=amcp_agent_...
mcp-stdio:
	go run $(PKG) mcp-stdio

migrate:
	go run $(PKG) migrate

# usage: make create-org NAME="Acme"
create-org:
	go run $(PKG) admin create-org --name "$(NAME)"

test:
	go test ./...

test-integration:
	go test -tags integration -count=1 ./...

test-race:
	go test -race -tags integration -count=1 ./...

vet:
	go vet ./...
	go vet -tags integration ./...

fmt:
	gofmt -s -w .

lint:
	golangci-lint run ./...

up:
	docker compose up -d --wait platform-db sample-db

down:
	docker compose down

docker-build:
	docker build -t analytic-mcp:dev .

# Full stack in containers: platform-db, sample-db and the app on 127.0.0.1:8080.
compose-up:
	docker compose up -d --build --wait
