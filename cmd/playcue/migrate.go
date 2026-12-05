package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/elleryq/playcue/internal/store"
)

// MigrateCmd 執行資料庫 migration（見 ADR 0014）。
type MigrateCmd struct{}

// Run 執行 migrate 子指令。
func (c *MigrateCmd) Run(g *Globals, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := store.Open(ctx, g.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	return store.Migrate(ctx, pool, logger)
}
