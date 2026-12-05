package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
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
func (c *ServeCmd) Run(_ *Globals, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return c.run(ctx, logger.With("role", c.Role))
}

func (c *ServeCmd) run(ctx context.Context, logger *slog.Logger) error {
	logger.Info("starting playcue", "version", resolveVersion())
	// TODO: 依角色啟動 API 與 worker 元件。
	<-ctx.Done()
	logger.Info("shutting down")
	return nil
}
