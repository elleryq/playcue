// Package storetest 提供需要 PostgreSQL 的測試使用的輔助函式。
package storetest

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"sync"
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
// 需要 schema 的測試改用 storetest/migrated，不必每次執行 migration。
func NewDatabase(t testing.TB) string {
	t.Helper()
	return newDatabase(t, URL(t), "")
}

// NewDatabaseFromTemplate 同 NewDatabase，內容從 template 複製。template 以 key 識別，不存在時建立並以
// prepare 準備內容；prepare 回傳前要關閉它的連線。
//
// template 由使用同一個 PostgreSQL 的所有測試行程共用，不會刪除。
func NewDatabaseFromTemplate(t testing.TB, key string, prepare func(ctx context.Context, dsn string) error) string {
	t.Helper()
	base := URL(t)
	name := "playcue_template_" + key
	if err := ensureTemplate(context.Background(), base, name, prepare); err != nil {
		t.Fatalf("prepare template database: %v", err)
	}
	return newDatabase(t, base, name)
}

// templates 是這個行程已經確認存在的 template。
var templates struct {
	sync.Mutex
	ready map[string]bool
}

// templateLockID 是建立 template 時取得的 advisory lock ID：go test 同時執行多個套件，只有一個負責建立。
// advisory lock 以資料庫為範圍，所以同一個 PostgreSQL 的測試要使用相同的連線字串。
const templateLockID int64 = 0x706c6179747064 // "playtpd"

func ensureTemplate(ctx context.Context, base, name string, prepare func(context.Context, string) error) error {
	templates.Lock()
	defer templates.Unlock()
	if templates.ready[name] {
		return nil
	}
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }() // 關閉連線時放開 advisory lock
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", templateLockID); err != nil {
		return err
	}
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		// 準備好之後才改成正式的名稱，中斷時不會留下不完整的 template。
		tmp := name + "_new"
		ident := pgx.Identifier{tmp}.Sanitize()
		dsn, err := replaceDatabase(base, tmp)
		if err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)"); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "CREATE DATABASE "+ident); err != nil {
			return err
		}
		if err := prepare(ctx, dsn); err != nil {
			return err
		}
		// 有其他連線時不能複製；禁止連線也避免內容被改掉。
		if _, err := conn.Exec(ctx, "ALTER DATABASE "+ident+" WITH ALLOW_CONNECTIONS false"); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "ALTER DATABASE "+ident+" RENAME TO "+pgx.Identifier{name}.Sanitize()); err != nil {
			return err
		}
	}
	if templates.ready == nil {
		templates.ready = map[string]bool{}
	}
	templates.ready[name] = true
	return nil
}

// newDatabase 建立測試用的資料庫；template 為空字串時是空的資料庫。
func newDatabase(t testing.TB, base, template string) string {
	t.Helper()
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
	create := "CREATE DATABASE " + ident
	if template != "" {
		create += " TEMPLATE " + pgx.Identifier{template}.Sanitize()
	}
	if _, err := conn.Exec(ctx, create); err != nil {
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
