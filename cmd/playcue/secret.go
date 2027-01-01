package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/job"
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
	return reencrypt(ctx, pool, keys, settings.NewDefaultRegistry(), logger)
}

// reencrypt 在一個交易中重新加密所有存放密文的資料表，並移除舊金鑰的登記。
func reencrypt(ctx context.Context, pool *pgxpool.Pool, keys *secret.Keyring, reg *settings.Registry, logger *slog.Logger) error {
	st := settings.NewStore(reg, pool, keys, logger)
	// 新增存放密文的資料表時加在這裡。
	tables := []struct {
		name string
		run  func(context.Context, pgx.Tx) (int, error)
	}{
		{"settings", st.Reencrypt},
		{"credentials", credential.New(pool, keys).Reencrypt},
		{"job_passwords", func(ctx context.Context, tx pgx.Tx) (int, error) { return job.ReencryptPasswords(ctx, tx, keys) }},
	}
	counts := make([]any, 0, 2*len(tables))
	removed, err := secret.Rotate(ctx, pool, keys, func(ctx context.Context, tx pgx.Tx) error {
		var errs []error
		for _, t := range tables {
			n, err := t.run(ctx, tx)
			if err != nil {
				errs = append(errs, fmt.Errorf("re-encrypt %s: %w", t.name, err))
			}
			counts = append(counts, t.name, n)
		}
		return errors.Join(errs...)
	})
	if err != nil {
		return err
	}
	logger.Info("all secrets use the first encryption key; the other keys can be removed from the configuration",
		"removed_key_ids", removed, slog.Group("reencrypted", counts...))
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
