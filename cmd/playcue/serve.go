package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/elleryq/playcue/internal/store"
)

// 行程角色（見 ADR 0008）。
const (
	RoleAPI    = "api"
	RoleWorker = "worker"
	RoleAll    = "all"
)

// ServeCmd 啟動 Playcue 伺服器。
type ServeCmd struct {
	Role string `help:"Process role (${enum})." env:"PLAYCUE_ROLE" enum:"api,worker,all" default:"all"`
}

// Run 執行 serve 子指令。
func (c *ServeCmd) Run(g *Globals, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger = logger.With("role", c.Role)
	logger.Info("starting playcue", "version", resolveVersion())

	pool, err := store.Open(ctx, g.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	// serve 不自動執行 migration（見 ADR 0020）。
	if err := store.CheckMigrations(ctx, pool); err != nil {
		return err
	}
	return c.run(ctx, logger)
}

func (c *ServeCmd) run(ctx context.Context, logger *slog.Logger) error {
	// TODO: 依角色啟動 API 與 worker 元件。
	<-ctx.Done()
	logger.Info("shutting down")
	return nil
}
