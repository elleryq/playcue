package core_test

import (
	"log/slog"
	"slices"
	"testing"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

// core.ActorConstraints 要與資料庫中 created_by_id／modified_by_id 指向 users 的外鍵完全一致：
// 新增有這兩個欄位的資料表時，這個測試提醒要把外鍵加入清單（或另外處理）。
func TestActorConstraints(t *testing.T) {
	ctx := t.Context()
	pool, err := store.Open(ctx, storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}

	rows, err := pool.Query(ctx, `
		SELECT c.conname
		FROM pg_constraint c
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey)
		WHERE c.contype = 'f'
		  AND c.confrelid = 'users'::regclass
		  AND a.attname IN ('created_by_id', 'modified_by_id')
		  AND cardinality(c.conkey) = 1
		ORDER BY c.conname`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		got = append(got, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := core.ActorConstraints()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("actor foreign keys in database = %v, ActorConstraints = %v", got, want)
	}
}
