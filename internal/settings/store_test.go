package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	pool := migrated.NewPool(t)
	return NewStore(newTestRegistry(t), pool, nil, logger)
}

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func TestStoreDefaults(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()

	v, err := s.Get(ctx, "DEFAULT_JOB_TIMEOUT")
	if err != nil {
		t.Fatal(err)
	}
	if v.Value != int64(0) || !v.IsDefault() {
		t.Errorf("got %+v, want default 0", v)
	}
	if b, err := s.Bool(ctx, "ACTIVITY_STREAM_ENABLED"); err != nil || !b {
		t.Errorf("Bool = %v, %v; want true", b, err)
	}
	if u, err := s.String(ctx, "TOWER_URL_BASE"); err != nil || u != "" {
		t.Errorf("String(null) = %q, %v; want empty", u, err)
	}
	if _, err := s.Get(ctx, "NOPE"); !errors.Is(err, ErrUnknownSetting) {
		t.Errorf("err = %v, want ErrUnknownSetting", err)
	}
	if _, err := s.Bool(ctx, "DEFAULT_JOB_TIMEOUT"); err == nil {
		t.Error("expected type mismatch error")
	}
}

func TestStoreSetAndReset(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()

	err := s.Set(ctx, map[string]json.RawMessage{
		"DEFAULT_JOB_TIMEOUT": raw(`3600`),
		"AD_HOC_COMMANDS":     raw(`["ping", "setup"]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.Int(ctx, "DEFAULT_JOB_TIMEOUT"); err != nil || n != 3600 {
		t.Errorf("Int = %d, %v; want 3600", n, err)
	}
	if l, err := s.StringList(ctx, "AD_HOC_COMMANDS"); err != nil || !reflect.DeepEqual(l, []string{"ping", "setup"}) {
		t.Errorf("StringList = %v, %v", l, err)
	}
	v, _ := s.Get(ctx, "DEFAULT_JOB_TIMEOUT")
	if v.IsDefault() {
		t.Error("expected modified value")
	}

	if err := s.Reset(ctx, "DEFAULT_JOB_TIMEOUT"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Int(ctx, "DEFAULT_JOB_TIMEOUT"); n != 0 {
		t.Errorf("after reset = %d, want 0", n)
	}
	if err := s.Reset(ctx, "SYSTEM_ID"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("reset read-only: err = %v, want ErrReadOnly", err)
	}
}

// 任一個值驗證失敗時，整批都不修改，並列出所有錯誤。
func TestStoreSetIsAtomic(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()

	err := s.Set(ctx, map[string]json.RawMessage{
		"DEFAULT_JOB_TIMEOUT":     raw(`60`),
		"ACTIVITY_STREAM_ENABLED": raw(`"yes"`),
		"SYSTEM_ID":               raw(`"x"`),
		"NOPE":                    raw(`1`),
	})
	verr, ok := errors.AsType[ValidationError](err)
	if !ok {
		t.Fatalf("err = %v, want ValidationError", err)
	}
	for _, key := range []string{"ACTIVITY_STREAM_ENABLED", "SYSTEM_ID", "NOPE"} {
		if _, ok := verr[key]; !ok {
			t.Errorf("missing error for %s in %v", key, verr)
		}
	}
	if _, ok := verr["DEFAULT_JOB_TIMEOUT"]; ok {
		t.Errorf("unexpected error for valid value: %v", verr)
	}
	if n, _ := s.Int(ctx, "DEFAULT_JOB_TIMEOUT"); n != 0 {
		t.Errorf("DEFAULT_JOB_TIMEOUT = %d, want unchanged 0", n)
	}
}

func TestStoreList(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	if err := s.Set(ctx, map[string]json.RawMessage{"LOG_AGGREGATOR_LEVEL": raw(`"ERROR"`)}); err != nil {
		t.Fatal(err)
	}
	values, err := s.List(ctx, "system")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, v := range values {
		got[v.Key] = v.Value
	}
	want := map[string]any{
		"ACTIVITY_STREAM_ENABLED": true,
		"LOG_AGGREGATOR_LEVEL":    "ERROR",
		"TOWER_URL_BASE":          nil,
		"SYSTEM_ID":               "default-id",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %v, want %v", got, want)
	}
}

// 資料庫中的值不符合目前的定義時改用預設值，不讓整個列表失敗。
func TestStoreInvalidStoredValue(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	if _, err := s.pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('DEFAULT_JOB_TIMEOUT', '"soon"')`); err != nil {
		t.Fatal(err)
	}
	v, err := s.Get(ctx, "DEFAULT_JOB_TIMEOUT")
	if err != nil {
		t.Fatal(err)
	}
	if v.Value != int64(0) || !v.IsDefault() {
		t.Errorf("got %+v, want default", v)
	}
	if _, err := s.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
}

// Set 對 jsonb 無法儲存的值回傳 ValidationError，而不是資料庫錯誤。
func TestStoreSetRejectsValuesPostgresCannotStore(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	for key, value := range map[string]string{
		"AWX_TASK_ENV":        `{"A":"x\u0000y"}`,
		"DEFAULT_JOB_TIMEOUT": `3600]`,
	} {
		err := s.Set(ctx, map[string]json.RawMessage{key: raw(value)})
		if _, ok := errors.AsType[ValidationError](err); !ok {
			t.Errorf("Set %s=%s: err = %v, want ValidationError", key, value, err)
		}
	}
}

// 寫入的是正規化後的 JSON；Go 會把孤立的 surrogate 換成 U+FFFD，jsonb 才能接受。
func TestStoreSetNormalizesJSON(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	if err := s.Set(ctx, map[string]json.RawMessage{"TOWER_URL_BASE": raw(`"x\ud800"`)}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.String(ctx, "TOWER_URL_BASE"); err != nil || got != "x\uFFFD" {
		t.Errorf("got %q, %v", got, err)
	}
}

// 呼叫端修改回傳的值，不會影響之後讀到的預設值。
func TestStoreReturnsCopiesOfDefaults(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()

	l, err := s.StringList(ctx, "AD_HOC_COMMANDS")
	if err != nil {
		t.Fatal(err)
	}
	l[0] = "raw"
	v, _ := s.Get(ctx, "AWX_TASK_ENV")
	v.Value.(map[string]any)["X"] = "y"
	values, _ := s.List(ctx, "jobs")
	for _, v := range values {
		if v.Key == "AD_HOC_COMMANDS" {
			v.Value.([]string)[1] = "raw"
		}
	}

	if l, _ := s.StringList(ctx, "AD_HOC_COMMANDS"); !reflect.DeepEqual(l, []string{"command", "shell"}) {
		t.Errorf("default changed: %v", l)
	}
	if v, _ := s.Get(ctx, "AWX_TASK_ENV"); len(v.Value.(map[string]any)) != 0 {
		t.Errorf("default changed: %v", v.Value)
	}
}

// 同一筆無效的值只警告一次；值改變後再警告。
func TestStoreWarnsOncePerInvalidValue(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	var buf bytes.Buffer
	s.logger = slog.New(slog.NewTextHandler(&buf, nil))

	insert := func(value string) {
		t.Helper()
		_, err := s.pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('DEFAULT_JOB_TIMEOUT', $1)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, value)
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(`"soon"`)
	for range 3 {
		if _, err := s.Get(ctx, "DEFAULT_JOB_TIMEOUT"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.List(ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(buf.String(), "stored setting is invalid"); n != 1 {
		t.Errorf("warnings = %d, want 1:\n%s", n, buf.String())
	}
	insert(`"later"`)
	if _, err := s.Get(ctx, "DEFAULT_JOB_TIMEOUT"); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(buf.String(), "stored setting is invalid"); n != 2 {
		t.Errorf("warnings = %d, want 2", n)
	}
}

// 唯讀設定不能以 Set／Reset 修改，但會讀取系統寫入資料庫的值。
func TestStoreReadOnlyReadsStoredValue(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	if v, _ := s.String(ctx, "SYSTEM_ID"); v != "default-id" {
		t.Errorf("without row = %q, want default", v)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('SYSTEM_ID', '"generated"')`); err != nil {
		t.Fatal(err)
	}
	v, err := s.Get(ctx, "SYSTEM_ID")
	if err != nil {
		t.Fatal(err)
	}
	if v.Value != "generated" || v.IsDefault() {
		t.Errorf("got %+v, want stored value", v)
	}
	values, _ := s.List(ctx, "system")
	for _, v := range values {
		if v.Key == "SYSTEM_ID" && v.Value != "generated" {
			t.Errorf("List SYSTEM_ID = %v", v.Value)
		}
	}
	if err := s.Set(ctx, map[string]json.RawMessage{"SYSTEM_ID": raw(`"x"`)}); err == nil {
		t.Error("Set on read-only setting succeeded")
	}
	if err := s.Reset(ctx, "SYSTEM_ID"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Reset err = %v, want ErrReadOnly", err)
	}
}

// Bools 以一次查詢讀取多個布林設定，規則與 Bool 相同（#49）。
func TestStoreBools(t *testing.T) {
	ctx := t.Context()
	r := NewRegistry()
	if err := r.RegisterCategory(Category{Slug: "system", Name: "System"}); err != nil {
		t.Fatal(err)
	}
	r.MustRegister(
		Definition{Key: "A", Category: "system", Type: Bool, Default: true},
		Definition{Key: "B", Category: "system", Type: Bool, Default: false},
		Definition{Key: "C", Category: "system", Type: Bool, Default: true},
		Definition{Key: "D", Category: "system", Type: Bool, Default: false, NoFallback: true},
		Definition{Key: "N", Category: "system", Type: Int, Default: 0},
	)
	pool := migrated.NewPool(t)
	s := NewStore(r, pool, nil, slog.New(slog.DiscardHandler))

	got, err := s.Bools(ctx, "A", "B", "C")
	if err != nil || !reflect.DeepEqual(got, []bool{true, false, true}) {
		t.Errorf("defaults = %v, %v", got, err)
	}
	// 修改過的值；不合格的值改用預設值（同 Bool）。
	if _, err := pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('B', 'true'), ('C', '"nope"')`); err != nil {
		t.Fatal(err)
	}
	got, err = s.Bools(ctx, "C", "B", "A")
	if err != nil || !reflect.DeepEqual(got, []bool{true, true, true}) {
		t.Errorf("stored = %v, %v", got, err)
	}
	for _, key := range []string{"A", "B", "C"} {
		if b, err := s.Bool(ctx, key); err != nil || b != got[map[string]int{"C": 0, "B": 1, "A": 2}[key]] {
			t.Errorf("Bool(%s) = %v, %v; differs from Bools", key, b, err)
		}
	}
	// NoFallback 的設定不合格時回傳錯誤；未知的設定與型別不符也是錯誤。
	if _, err := pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('D', '1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Bools(ctx, "A", "D"); err == nil {
		t.Error("invalid NoFallback value accepted")
	}
	if _, err := s.Bools(ctx, "A", "NOPE"); !errors.Is(err, ErrUnknownSetting) {
		t.Errorf("unknown key: err = %v", err)
	}
	if _, err := s.Bools(ctx, "N"); err == nil {
		t.Error("type mismatch accepted")
	}
}

// 與目前的值相同時不寫入也不記錄；同時修改同一個設定時，紀錄的舊值是前一個交易寫入的值。
func TestStoreRecordsChanges(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	set := func(v string) error { return s.Set(ctx, map[string]json.RawMessage{"DEFAULT_JOB_TIMEOUT": raw(v)}) }
	changes := func() []string {
		t.Helper()
		rows, err := s.pool.Query(ctx, "SELECT operation || changes::text FROM activity_stream WHERE object_name = 'DEFAULT_JOB_TIMEOUT' ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if err := set("0"); err != nil { // 預設值
		t.Fatal(err)
	}
	if v, err := s.Get(ctx, "DEFAULT_JOB_TIMEOUT"); err != nil || !v.IsDefault() || len(changes()) != 0 {
		t.Errorf("setting the default value: %+v, %v, %v", v, err, changes())
	}

	// 還沒有資料列時同時修改：第二個交易等第一個結束。
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := s.Update(ctx, tx, nil, map[string]json.RawMessage{"DEFAULT_JOB_TIMEOUT": raw("1")}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- set("2") }()
	for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("the second transaction did not wait: %v", err)
		default:
		}
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := s.Reset(ctx, "DEFAULT_JOB_TIMEOUT"); err != nil {
		t.Fatal(err)
	}
	if err := s.Reset(ctx, "DEFAULT_JOB_TIMEOUT"); err != nil { // 已經是預設值
		t.Fatal(err)
	}
	// 資料庫中的值不合格時，可以改成預設值，紀錄中是原本的內容。
	if _, err := s.pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('DEFAULT_JOB_TIMEOUT', '"bad"')`); err != nil {
		t.Fatal(err)
	}
	if err := set("0"); err != nil {
		t.Fatal(err)
	}
	want := []string{"0, 1", "1, 2", "2, 0", `"bad", 0`}
	for i, w := range want {
		want[i] = `update{"DEFAULT_JOB_TIMEOUT": [` + w + `]}`
	}
	if got := changes(); !reflect.DeepEqual(got, want) {
		t.Errorf("changes = %q, want %q", got, want)
	}
}
