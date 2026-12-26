package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
)

// SecretCmd 管理加密的機密欄位。
type SecretCmd struct {
	Reencrypt SecretReencryptCmd `cmd:"" help:"Re-encrypt all secrets with the first encryption key, so that the other keys can be removed."`
}

// SecretReencryptCmd 是更換金鑰的最後一步（ADR 0043）。
type SecretReencryptCmd struct{}

// Run 執行 secret reencrypt 子指令。
func (c *SecretReencryptCmd) Run(g *Globals, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	keys, err := g.keyring()
	if err != nil {
		return err
	}
	pool, err := store.Open(ctx, g.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.CheckMigrations(ctx, pool); err != nil {
		return err
	}
	if err := secret.RegisterKeys(ctx, pool, keys); err != nil {
		return err
	}
	return reencrypt(ctx, pool, keys, settings.NewDefaultRegistry(), logger)
}

// reencrypt 重新加密所有存放密文的資料表，全部成功後才刪除舊金鑰的登記。
func reencrypt(ctx context.Context, pool *pgxpool.Pool, keys *secret.Keyring, reg *settings.Registry, logger *slog.Logger) error {
	// 新增存放密文的資料表時加在這裡。
	for _, t := range []struct {
		name string
		run  func(context.Context) (int, error)
	}{
		{"settings", settings.NewStore(reg, pool, keys, logger).Reencrypt},
	} {
		n, err := t.run(ctx)
		if err != nil {
			return fmt.Errorf("re-encrypt %s: %w", t.name, err)
		}
		logger.Info("re-encrypted secrets", "table", t.name, "count", n)
	}
	removed, err := secret.ForgetOldKeys(ctx, pool, keys)
	if err != nil {
		return err
	}
	logger.Info("all secrets use the first encryption key; the other keys can be removed from the configuration", "removed_key_ids", removed)
	return nil
}

// keyring 解析設定中的金鑰。
func (g *Globals) keyring() (*secret.Keyring, error) {
	k, err := secret.ParseKeys(g.EncryptionKeys)
	if errors.Is(err, secret.ErrNoKey) {
		return nil, fmt.Errorf("%w: set $PLAYCUE_ENCRYPTION_KEYS or $PLAYCUE_ENCRYPTION_KEYS_FILE (generate a key with `openssl rand -base64 32`)", err)
	}
	return k, err
}
