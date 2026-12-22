package store

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/store/storetest"
)

var testMigrations = fstest.MapFS{
	"00001_create_widgets.sql": {Data: []byte(`-- +goose Up
CREATE TABLE widgets (id bigserial PRIMARY KEY, name text NOT NULL);
-- +goose Down
DROP TABLE widgets;
`)},
	"00002_add_widget_color.sql": {Data: []byte(`-- +goose Up
ALTER TABLE widgets ADD COLUMN color text;
-- +goose Down
ALTER TABLE widgets DROP COLUMN color;
`)},
}

func openTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := Open(t.Context(), storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestOpenRequiresURL(t *testing.T) {
	if _, err := Open(t.Context(), ""); !errors.Is(err, ErrNoDatabaseURL) {
		t.Fatalf("err = %v, want ErrNoDatabaseURL", err)
	}
}

func TestOpenDoesNotLeakPassword(t *testing.T) {
	_, err := Open(t.Context(), "postgres://user:s3cret@%zz/db")
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error leaks password: %v", err)
	}
}

func TestOpenSetsApplicationName(t *testing.T) {
	pool := openTestDB(t)
	var name string
	if err := pool.QueryRow(t.Context(), "SELECT current_setting('application_name')").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != applicationName {
		t.Errorf("application_name = %q, want %q", name, applicationName)
	}
}

// timestamptz 不論主機的時區都讀成 UTC（#75）：pgx 預設的 time.Local 即使
// 時區是 UTC 也是另一個 *time.Location，所以這裡比較指標。
func TestOpenScansTimestamptzAsUTC(t *testing.T) {
	pool := openTestDB(t)
	var ts time.Time
	var tss []time.Time
	var nullable *time.Time
	var pgs []pgtype.Timestamptz
	err := pool.QueryRow(t.Context(),
		"SELECT '2026-12-13 14:29:15.162875+08'::timestamptz, ARRAY[now()], now(), ARRAY[now()]").Scan(&ts, &tss, &nullable, &pgs)
	if err != nil {
		t.Fatal(err)
	}
	for i, l := range []*time.Location{ts.Location(), tss[0].Location(), nullable.Location(), pgs[0].Time.Location()} {
		if l != time.UTC {
			t.Errorf("location %d = %v, want UTC", i, l)
		}
	}
	if got, want := ts.Format(time.RFC3339Nano), "2026-12-13T06:29:15.162875Z"; got != want {
		t.Errorf("ts = %s, want %s", got, want)
	}
}

// session 的時區預設為 UTC：時間轉成文字（篩選的 startswith 等）與 API 的輸出一致。
// 資料庫的預設時區是其他時區時也一樣；連線字串指定時保留。
func TestOpenSetsUTCTimeZone(t *testing.T) {
	const query = "SELECT '2026-12-13 14:29:15+08'::timestamptz::text"
	url := storetest.NewDatabase(t)
	text := func(url string) string {
		t.Helper()
		pool, err := Open(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		var got string
		if err := pool.QueryRow(t.Context(), query).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	pool, err := Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(t.Context(), "DO $$BEGIN EXECUTE format('ALTER DATABASE %I SET timezone = %L', current_database(), 'America/New_York'); END$$")
	pool.Close()
	if err != nil {
		t.Fatal(err)
	}

	if got, want := text(url), "2026-12-13 06:29:15+00"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	if got, want := text(url+sep+"timezone=Asia/Taipei"), "2026-12-13 14:29:15+08"; got != want {
		t.Errorf("text with timezone=Asia/Taipei = %q, want %q", got, want)
	}
}

func TestMigrate(t *testing.T) {
	pool := openTestDB(t)
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)

	if err := checkMigrations(ctx, pool, testMigrations); !errors.Is(err, ErrPendingMigrations) {
		t.Fatalf("before migrate: err = %v, want ErrPendingMigrations", err)
	}
	if err := migrate(ctx, pool, testMigrations, logger); err != nil {
		t.Fatal(err)
	}
	if err := checkMigrations(ctx, pool, testMigrations); err != nil {
		t.Fatalf("after migrate: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO widgets (name, color) VALUES ('a', 'red')"); err != nil {
		t.Fatalf("schema not applied: %v", err)
	}
	// 再執行一次不應有任何變化。
	if err := migrate(ctx, pool, testMigrations, logger); err != nil {
		t.Fatal(err)
	}
}

// 多個副本同時執行 migrate 時，advisory lock 讓它們依序執行而不衝突。
func TestMigrateConcurrently(t *testing.T) {
	pool := openTestDB(t)
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)

	const n = 4
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = migrate(ctx, pool, testMigrations, logger) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if err := checkMigrations(ctx, pool, testMigrations); err != nil {
		t.Fatal(err)
	}
}

// 正式的 migration 必須能在空資料庫上套用。
func TestEmbeddedMigrations(t *testing.T) {
	pool := openTestDB(t)
	if err := Migrate(t.Context(), pool, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := CheckMigrations(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
}

func TestNoMigrations(t *testing.T) {
	pool := openTestDB(t)
	empty := fstest.MapFS{}
	if err := migrate(context.Background(), pool, empty, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := checkMigrations(t.Context(), pool, empty); err != nil {
		t.Fatal(err)
	}
}
