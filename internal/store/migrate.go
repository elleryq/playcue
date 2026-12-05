package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations
var embedded embed.FS

// migrationLockID 是執行 migration 時取得的 advisory lock ID，
// 確保多個副本同時執行時只有一個在套用 migration。
const migrationLockID int64 = 0x706c61796375 // "playcue"

// ErrPendingMigrations 表示資料庫還有尚未套用的 migration。
var ErrPendingMigrations = errors.New("database has pending migrations; run `playcue migrate`")

// Migrations 回傳 embed 進執行檔的 migration 檔案。
func Migrations() fs.FS {
	fsys, err := fs.Sub(embedded, "migrations")
	if err != nil {
		panic(err) // embed 的目錄一定存在
	}
	return fsys
}

// Migrate 套用所有尚未套用的 migration。
func Migrate(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	return migrate(ctx, pool, Migrations(), logger)
}

// CheckMigrations 確認資料庫的 schema 是最新的，否則回傳 ErrPendingMigrations。
func CheckMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	return checkMigrations(ctx, pool, Migrations())
}

func migrate(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, logger *slog.Logger) error {
	return withProvider(pool, fsys, func(p *goose.Provider) error {
		results, err := p.Up(ctx)
		for _, r := range results {
			logger.Info("applied migration", "version", r.Source.Version, "path", r.Source.Path, "duration", r.Duration)
		}
		if err != nil {
			return fmt.Errorf("apply migrations: %w", err)
		}
		version, err := p.GetDBVersion(ctx)
		if err != nil {
			return fmt.Errorf("get schema version: %w", err)
		}
		logger.Info("database schema is up to date", "version", version, "applied", len(results))
		return nil
	}, func() error {
		logger.Info("no migrations to apply")
		return nil
	})
}

func checkMigrations(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS) error {
	return withProvider(pool, fsys, func(p *goose.Provider) error {
		pending, err := p.HasPending(ctx)
		if err != nil {
			return fmt.Errorf("check migrations: %w", err)
		}
		if pending {
			return ErrPendingMigrations
		}
		return nil
	}, func() error { return nil })
}

// withProvider 建立 goose provider 並執行 fn；沒有任何 migration 時改執行 empty。
func withProvider(pool *pgxpool.Pool, fsys fs.FS, fn func(*goose.Provider) error, empty func() error) (err error) {
	locker, err := lock.NewPostgresSessionLocker(
		lock.WithLockID(migrationLockID),
		lock.WithLockTimeout(1, 600), // 每秒重試，最多等 10 分鐘
	)
	if err != nil {
		return err
	}
	// goose 需要 database/sql；這裡借用同一個連線池，關閉 db 不會關閉 pool。
	db := stdlib.OpenDBFromPool(pool)
	defer func() { err = errors.Join(err, db.Close()) }()

	p, err := goose.NewProvider(goose.DialectPostgres, db, fsys,
		goose.WithSessionLocker(locker),
		goose.WithDisableGlobalRegistry(true),
	)
	if errors.Is(err, goose.ErrNoMigrations) {
		return empty()
	}
	if err != nil {
		return fmt.Errorf("load migrations: %w", err)
	}
	return fn(p)
}
