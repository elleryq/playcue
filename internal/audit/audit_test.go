package audit_test

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

type thing struct {
	name string
	tags []string
}

var thingSchema = audit.Define("thing", []audit.Field[thing]{
	{Name: "name", Get: func(t thing) any { return t.name }},
	{Name: "tags", Get: func(t thing) any { return t.tags }},
}, "secret")

func TestSchema(t *testing.T) {
	a := thing{"a", []string{"x"}}
	if got := thingSchema.Values(a, "secret"); !reflect.DeepEqual(got, audit.Changes{"name": "a", "tags": []string{"x"}, "secret": nil}) {
		t.Errorf("Values = %v", got)
	}
	if got := thingSchema.Diff(a, thing{"a", []string{"x"}}); len(got) != 0 {
		t.Errorf("Diff of equal = %v", got)
	}
	if got := thingSchema.Diff(a, thing{"b", []string{"x"}}, "secret"); !reflect.DeepEqual(got, audit.Changes{"name": [2]any{"a", "b"}, "secret": [2]any{}}) {
		t.Errorf("Diff = %v", got)
	}
	if !audit.Sensitive("thing", "secret") || audit.Sensitive("thing", "name") || audit.Sensitive("other", "secret") {
		t.Error("Sensitive is wrong")
	}
	defer func() {
		if recover() == nil {
			t.Error("undeclared secret did not panic")
		}
	}()
	thingSchema.Values(a, "name")
}

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := store.Open(t.Context(), storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(t.Context(), pool, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	return pool
}

func count(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM activity_stream").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRecord(t *testing.T) {
	pool := newPool(t)
	record := func(actor *int64) error {
		return pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			return audit.Record(t.Context(), tx, actor, audit.Entry{Operation: audit.Create, Object: audit.Object{Type: "thing", ID: 1}})
		})
	}
	if err := record(nil); err != nil {
		t.Fatal(err)
	}
	if err := record(new(int64(99))); !errors.Is(err, core.ErrUnknownActor) {
		t.Errorf("unknown actor err = %v", err)
	}
	if n := count(t, pool); n != 1 {
		t.Errorf("entries = %d", n)
	}
}

func TestCleaner(t *testing.T) {
	pool := newPool(t)
	ctx := t.Context()
	st := settings.NewStore(settings.NewDefaultRegistry(), pool, slog.New(slog.DiscardHandler))
	c := &audit.Cleaner{Conn: pool, Logger: slog.New(slog.DiscardHandler), Retention: func(ctx context.Context) (int64, error) {
		return st.Int(ctx, settings.ActivityRetentionDays)
	}}
	// 2500 筆超過預設的 365 天（需要多批），1 筆在 364 天前，1 筆是現在。
	if _, err := pool.Exec(ctx, `INSERT INTO activity_stream (operation, object_type, timestamp)
		SELECT 'create', 'thing', now() - make_interval(days => 366) FROM generate_series(1, 2500)
		UNION ALL SELECT 'create', 'thing', now() - make_interval(days => 364)
		UNION ALL SELECT 'create', 'thing', now()`); err != nil {
		t.Fatal(err)
	}
	set := func(raw string) {
		t.Helper()
		if _, err := pool.Exec(ctx, "INSERT INTO settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value", settings.ActivityRetentionDays, raw); err != nil {
			t.Fatal(err)
		}
	}
	clean := func(want int64, left int) {
		t.Helper()
		if n, err := c.Clean(ctx); err != nil || n != want {
			t.Errorf("Clean = %d, %v, want %d", n, err, want)
		}
		if n := count(t, pool); n != left {
			t.Errorf("entries = %d, want %d", n, left)
		}
	}
	set("0") // 永久保留
	clean(0, 2502)
	for _, invalid := range []string{`-1`, `"x"`, `null`, `36501`} {
		set(invalid)
		if n, err := c.Clean(ctx); err == nil || n != 0 {
			t.Errorf("Clean with retention %s = %d, %v", invalid, n, err)
		}
	}
	if err := st.Reset(ctx, settings.ActivityRetentionDays); err != nil {
		t.Fatal(err)
	}
	// 其他副本正在清理。
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(0x706c61796163)); err != nil {
		t.Fatal(err)
	}
	clean(0, 2502)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	clean(2500, 2)
	set("1")
	clean(1, 1)
}
