package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"analytic_mcp/internal/audit"
	"analytic_mcp/internal/config"
	"analytic_mcp/internal/connections"
	"analytic_mcp/internal/credentials"
	"analytic_mcp/internal/crypto"
	"analytic_mcp/internal/organization"
	"analytic_mcp/internal/platformdb"
	"analytic_mcp/internal/query"
	"analytic_mcp/internal/schema"
	mcptransport "analytic_mcp/internal/transport/mcp"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// app holds every service, wired explicitly. close releases the customer pools and
// the platform database.
type app struct {
	db            *sql.DB
	organizations *organization.Service
	connections   *connections.Service
	manager       *connections.Manager
	credentials   *credentials.Service
	schema        *schema.Service
	executor      *query.Executor
	audit         *audit.Recorder
}

func buildApp(ctx context.Context, cfg config.Config, logger *slog.Logger) (*app, error) {
	db, err := platformdb.Open(ctx, cfg.PlatformDSN)
	if err != nil {
		return nil, err
	}
	sealer, err := crypto.NewSealer(cfg.EncryptionKey)
	if err != nil {
		_ = db.Close() // already failing; the sealer error is the one to report
		return nil, err
	}
	guard := connections.NewGuard(cfg.Network)
	repo := connections.NewRepository(db)
	manager := connections.NewManager(repo, sealer, guard, cfg.Pool, logger)
	conns := connections.NewService(repo, manager, sealer, guard)

	return &app{
		db:            db,
		organizations: organization.NewService(db),
		connections:   conns,
		manager:       manager,
		credentials:   credentials.NewService(db, conns),
		schema:        schema.NewService(manager, schema.NewPostgresInspector(), cfg.SchemaCacheTTL, logger),
		executor:      query.NewExecutor(manager, cfg.Query, logger),
		audit:         audit.NewRecorder(db, logger),
	}, nil
}

func (a *app) mcpDeps(logger *slog.Logger) mcptransport.Deps {
	return mcptransport.Deps{
		Connections: a.connections,
		Schema:      a.schema,
		Executor:    a.executor,
		Audit:       a.audit,
		Logger:      logger,
		Version:     version,
	}
}

func (a *app) close() error {
	return errors.Join(a.manager.CloseAll(), a.db.Close())
}
