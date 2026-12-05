// Package storetest 提供需要 PostgreSQL 的測試使用的輔助函式。
package storetest

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// EnvDatabaseURL 是測試用 PostgreSQL 的連線字串環境變數。
// 使用者必須有建立資料庫的權限。
const EnvDatabaseURL = "PLAYCUE_TEST_DATABASE_URL"

// URL 回傳測試用 PostgreSQL 的連線字串；未設定時略過測試。
func URL(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv(EnvDatabaseURL)
	if dsn == "" {
		t.Skipf("%s is not set; skipping test that needs PostgreSQL", EnvDatabaseURL)
	}
	return dsn
}

// NewDatabase 建立一個只給這個測試使用的空資料庫，測試結束時刪除，
// 並回傳它的連線字串。未設定 PLAYCUE_TEST_DATABASE_URL 時略過測試。
func NewDatabase(t testing.TB) string {
	t.Helper()
	base := URL(t)
	ctx := context.Background()

	cfg, err := pgx.ParseConfig(base)
	if err != nil {
		t.Fatalf("parse %s: %v", EnvDatabaseURL, err)
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	name := "playcue_test_" + rand.Text()[:16]
	ident := pgx.Identifier{name}.Sanitize()
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+ident); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Errorf("connect to drop test database: %v", err)
			return
		}
		defer func() { _ = conn.Close(ctx) }()
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)"); err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})

	dsn, err := replaceDatabase(base, name)
	if err != nil {
		t.Fatalf("build test database URL: %v", err)
	}
	return dsn
}

// replaceDatabase 把連線字串中的資料庫換成 name，支援 URL 與 key=value 格式。
func replaceDatabase(dsn, name string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", err
		}
		u.Path = "/" + name
		u.RawPath = ""
		return u.String(), nil
	}
	// key=value 格式中，後出現的同名參數會覆蓋前面的。
	return dsn + " dbname=" + name, nil
}
