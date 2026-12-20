// Package migrated 提供已經套用所有 migration 的測試資料庫。
//
// 與 storetest 分開，因為 store 套件自己的測試也使用 storetest，storetest 不能 import store。
package migrated

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

// NewPool 建立一個只給這個測試使用、已經套用所有 migration 的資料庫，並回傳它的連線池；測試結束時
// 關閉並刪除。未設定 PLAYCUE_TEST_DATABASE_URL 時略過測試。
//
// migration 只在 template database 中執行一次，所以由 migration 產生的值（例如 INSTALL_UUID）在各測試中相同。
// 測試 migration 本身時改用 storetest.NewDatabase。
func NewPool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	key, err := migrationsKey(store.Migrations())
	if err != nil {
		t.Fatalf("hash migrations: %v", err)
	}
	pool, err := store.Open(t.Context(), storetest.NewDatabaseFromTemplate(t, key, migrate))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func migrate(ctx context.Context, dsn string) error {
	pool, err := store.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	return store.Migrate(ctx, pool, slog.New(slog.DiscardHandler))
}

// migrationsKey 回傳 migration 的檔名與內容的雜湊：內容改變時使用新的 template。
func migrationsKey(fsys fs.FS) (string, error) {
	h := sha256.New()
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		h.Write([]byte(path + "\x00"))
		h.Write(sum[:])
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:16], err
}
