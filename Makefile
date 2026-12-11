# Load local settings (copy .env.example to .env) into every recipe's environment.
-include .env
export

BINARY := bin/analytic-mcp
PKG    := ./cmd/analytic-mcp

.PHONY: build run migrate create-org test test-integration test-race vet fmt lint up down

build:
	go build -o $(BINARY) $(PKG)

run:
	go run $(PKG) serve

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
