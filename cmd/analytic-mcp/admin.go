package main

import (
	"context"
	"log/slog"

	"analytic_mcp/internal/config"
	"analytic_mcp/internal/platformdb"
)

func migrate(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	db, err := platformdb.Open(ctx, cfg.PlatformDSN)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }() // process exits right after
	return platformdb.Migrate(ctx, db, logger)
}
