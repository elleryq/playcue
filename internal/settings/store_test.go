package settings

import (
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"testing"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	pool, err := store.Open(ctx, storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool, logger); err != nil {
		t.Fatal(err)
	}
	return NewStore(newTestRegistry(t), pool, logger)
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
	if err := s.Reset(ctx, "INSTALL_UUID"); !errors.Is(err, ErrReadOnly) {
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
		"INSTALL_UUID":            raw(`"x"`),
		"NOPE":                    raw(`1`),
	})
	verr, ok := errors.AsType[ValidationError](err)
	if !ok {
		t.Fatalf("err = %v, want ValidationError", err)
	}
	for _, key := range []string{"ACTIVITY_STREAM_ENABLED", "INSTALL_UUID", "NOPE"} {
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
		"INSTALL_UUID":            "00000000-0000-0000-0000-000000000000",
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
