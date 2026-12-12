package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"analytic_mcp/internal/config"
	"analytic_mcp/internal/organization"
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

// admin runs operator commands. Migrations are applied first, so they work on a fresh
// platform database.
func admin(ctx context.Context, cfg config.Config, logger *slog.Logger, args []string) error {
	if len(args) == 0 || args[0] != "create-org" {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("unknown admin command")
	}
	fs := flag.NewFlagSet("admin create-org", flag.ContinueOnError)
	name := fs.String("name", "", "organization name (required)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("--name is required")
	}

	db, err := platformdb.Open(ctx, cfg.PlatformDSN)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }() // process exits right after
	if err := platformdb.Migrate(ctx, db, logger); err != nil {
		return err
	}

	org, key, err := organization.NewService(db).Create(ctx, *name)
	if err != nil {
		return err
	}
	return printOrg(os.Stdout, org, key)
}

func printOrg(w io.Writer, org organization.Organization, key string) error {
	_, err := fmt.Fprintf(w, "organization_id: %s\nname: %s\nadmin_key: %s\n\nStore the admin key now: it is not shown again.\n",
		org.ID, org.Name, key)
	return err
}
