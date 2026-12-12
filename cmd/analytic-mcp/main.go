// Command analytic-mcp runs the analytic_mcp server and its admin tooling.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"analytic_mcp/internal/auth"
	"analytic_mcp/internal/config"
	"analytic_mcp/internal/platformdb"
	"analytic_mcp/internal/ratelimit"
	httptransport "analytic_mcp/internal/transport/http"
	mcptransport "analytic_mcp/internal/transport/mcp"
)

const usage = `usage: analytic-mcp <command>

commands:
  serve                          apply migrations, then run the HTTP server (management API, /mcp, /healthz, /readyz)
  mcp-stdio                      serve MCP over stdin/stdout for a local client; the agent key comes from AMCP_AGENT_KEY
  migrate                        apply pending platform database migrations and exit
  admin create-org --name NAME   apply migrations, create an organization and print its admin key (shown once)
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("missing command")
	}

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch args[0] {
	case "serve":
		return serve(ctx, cfg, logger)
	case "mcp-stdio":
		return mcpStdio(ctx, cfg, logger)
	case "migrate":
		return migrate(ctx, cfg, logger)
	case "admin":
		return admin(ctx, cfg, logger, args[1:])
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func serve(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	a, err := buildApp(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() {
		if err := a.close(); err != nil {
			logger.Warn("closing databases", slog.String("detail", err.Error()))
		}
	}()
	if err := platformdb.Migrate(ctx, a.db, logger); err != nil {
		return err
	}

	limiter := ratelimit.New(cfg.RateLimit.PerMinute, cfg.RateLimit.Burst)
	go sweepLimiter(ctx, limiter) // exits when ctx is cancelled at shutdown

	mcpServer := mcptransport.NewServer(a.mcpDeps(logger), mcptransport.PrincipalFromTokenInfo)
	srv := &http.Server{
		Addr: cfg.HTTPAddr,
		Handler: httptransport.NewRouter(logger, httptransport.Options{
			Ready: a.db.PingContext,
			API: &httptransport.API{
				Authenticate: a.organizations.AuthenticateAdmin,
				Connections:  a.connections,
				Credentials:  a.credentials,
				Schema:       a.schema,
				Audit:        a.audit,
				Limiter:      limiter,
				Logger:       logger,
			},
			MCP: mcptransport.NewHTTPHandler(mcpServer, a.credentials.Authenticate, limiter, logger),
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("http server listening", slog.String("addr", cfg.HTTPAddr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	logger.Info("shutting down", slog.String("timeout", cfg.ShutdownTimeout.String()))
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return <-errCh
}

// sweepLimiter drops idle rate-limit buckets every few minutes until ctx is done.
func sweepLimiter(ctx context.Context, l *ratelimit.Limiter) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.Sweep(10 * time.Minute)
		}
	}
}

// mcpStdio serves MCP over stdin/stdout for one local agent. stdout carries the
// protocol, so logs go to stderr only. The key is re-checked on every tool call, so
// revoking it takes effect immediately.
func mcpStdio(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	key := os.Getenv("AMCP_AGENT_KEY")
	if key == "" {
		return errors.New("AMCP_AGENT_KEY is required for mcp-stdio")
	}
	a, err := buildApp(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() {
		if err := a.close(); err != nil {
			logger.Warn("closing databases", slog.String("detail", err.Error()))
		}
	}()
	if _, err := a.credentials.Authenticate(ctx, key); err != nil {
		return fmt.Errorf("AMCP_AGENT_KEY: %w", err)
	}

	principal := func(ctx context.Context, _ *mcp.CallToolRequest) (auth.Principal, error) {
		return a.credentials.Authenticate(ctx, key)
	}
	server := mcptransport.NewServer(a.mcpDeps(logger), principal)
	logger.Info("mcp stdio server started")
	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("mcp stdio: %w", err)
	}
	return nil
}
