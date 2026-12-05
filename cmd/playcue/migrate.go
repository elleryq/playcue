package main

import (
	"errors"
	"log/slog"
)

// MigrateCmd 執行資料庫 migration（見 ADR 0014）。
type MigrateCmd struct{}

// Run 執行 migrate 子指令。
func (c *MigrateCmd) Run(_ *Globals, _ *slog.Logger) error {
	// TODO: 實作 internal/store 後，以 goose 套用 migration。
	return errors.New("migrate is not implemented yet")
}
