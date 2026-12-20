package migrated

import (
	"testing"
	"testing/fstest"

	"github.com/elleryq/playcue/internal/store"
)

// 每個測試的資料庫都是最新的 schema，而且互相獨立。
func TestNewPool(t *testing.T) {
	ctx := t.Context()
	a := NewPool(t)
	b := NewPool(t)
	if err := store.CheckMigrations(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(ctx, "INSERT INTO users (username) VALUES ('alice')"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&n); err != nil || n != 0 {
		t.Errorf("users = %d, want 0, %v", n, err)
	}
}

func TestMigrationsKey(t *testing.T) {
	key := func(name, data string) string {
		t.Helper()
		k, err := migrationsKey(fstest.MapFS{name: {Data: []byte(data)}})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	base := key("00001_a.sql", "x")
	if key("00001_a.sql", "x") != base {
		t.Error("key is not stable")
	}
	if key("00001_a.sql", "y") == base || key("00001_b.sql", "x") == base {
		t.Error("key does not depend on the name and content")
	}
}
