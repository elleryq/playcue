package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/store/db"
)

var (
	// ErrUnknownSetting 表示設定沒有註冊。
	ErrUnknownSetting = errors.New("unknown setting")
	// ErrReadOnly 表示設定不能修改。
	ErrReadOnly = errors.New("setting is read-only")
)

// ValidationError 列出各設定的驗證錯誤，key 為設定名稱。
// API 層可以直接轉成以欄位為 key 的 400 回應。
type ValidationError map[string]string

func (e ValidationError) Error() string {
	var b strings.Builder
	b.WriteString("invalid settings: ")
	for i, k := range slices.Sorted(maps.Keys(e)) {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "%s: %s", k, e[k])
	}
	return b.String()
}

// Value 是設定目前的值。
type Value struct {
	Key   string
	Value any // 型別依 Definition.Type，見 Type 的說明
	// Modified 是最後修改的時間；使用預設值時為 nil。
	Modified *time.Time
}

// IsDefault 回傳是否使用預設值。
func (v Value) IsDefault() bool { return v.Modified == nil }

// Store 讀寫存在 PostgreSQL 中的執行期設定。
//
// 每次讀取都直接查詢資料庫，多個副本之間不需要同步快取。
type Store struct {
	reg    *Registry
	pool   *pgxpool.Pool
	logger *slog.Logger
}

// NewStore 建立 Store。
func NewStore(reg *Registry, pool *pgxpool.Pool, logger *slog.Logger) *Store {
	return &Store{reg: reg, pool: pool, logger: logger}
}

// Registry 回傳設定的註冊表。
func (s *Store) Registry() *Registry { return s.reg }

// Get 回傳單一設定目前的值。
func (s *Store) Get(ctx context.Context, key string) (Value, error) {
	d, ok := s.reg.byKey[key]
	if !ok {
		return Value{}, fmt.Errorf("%w: %s", ErrUnknownSetting, key)
	}
	if d.ReadOnly {
		return Value{Key: key, Value: d.Default}, nil
	}
	row, err := db.New(s.pool).GetSetting(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return Value{Key: key, Value: d.Default}, nil
	}
	if err != nil {
		return Value{}, fmt.Errorf("get setting %s: %w", key, err)
	}
	return s.value(d, row), nil
}

// List 依註冊順序回傳設定目前的值；category 為空字串時回傳全部。
func (s *Store) List(ctx context.Context, category string) ([]Value, error) {
	rows, err := db.New(s.pool).ListSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("list settings: %w", err)
	}
	stored := make(map[string]db.Setting, len(rows))
	for _, r := range rows {
		stored[r.Key] = r
	}
	var out []Value
	for _, d := range s.reg.defs {
		if category != "" && d.Category != category {
			continue
		}
		row, ok := stored[d.Key]
		if !ok || d.ReadOnly {
			out = append(out, Value{Key: d.Key, Value: d.Default})
			continue
		}
		out = append(out, s.value(d, row))
	}
	return out, nil
}

// Set 在同一個交易中修改多個設定。任一個設定驗證失敗時，全部都不修改，
// 並回傳列出所有錯誤的 ValidationError。
func (s *Store) Set(ctx context.Context, values map[string]json.RawMessage) error {
	invalid := ValidationError{}
	for key, raw := range values {
		d, ok := s.reg.byKey[key]
		switch {
		case !ok:
			invalid[key] = ErrUnknownSetting.Error()
		case d.ReadOnly:
			invalid[key] = ErrReadOnly.Error()
		default:
			if _, err := d.decode(raw); err != nil {
				invalid[key] = err.Error()
			}
		}
	}
	if len(invalid) > 0 {
		return invalid
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		// 依名稱排序，多個交易同時修改時以相同順序取得 row lock。
		for _, key := range slices.Sorted(maps.Keys(values)) {
			if err := q.UpsertSetting(ctx, db.UpsertSettingParams{Key: key, Value: values[key]}); err != nil {
				return fmt.Errorf("set setting %s: %w", key, err)
			}
		}
		return nil
	})
}

// Reset 讓設定回到預設值。
func (s *Store) Reset(ctx context.Context, keys ...string) error {
	for _, key := range keys {
		d, ok := s.reg.byKey[key]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUnknownSetting, key)
		}
		if d.ReadOnly {
			return fmt.Errorf("%w: %s", ErrReadOnly, key)
		}
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		for _, key := range keys {
			if err := q.DeleteSetting(ctx, key); err != nil {
				return fmt.Errorf("reset setting %s: %w", key, err)
			}
		}
		return nil
	})
}

// Bool 回傳布林設定的值。
func (s *Store) Bool(ctx context.Context, key string) (bool, error) {
	return get[bool](ctx, s, key, Bool)
}

// Int 回傳整數設定的值。
func (s *Store) Int(ctx context.Context, key string) (int64, error) {
	return get[int64](ctx, s, key, Int)
}

// String 回傳字串設定的值。
func (s *Store) String(ctx context.Context, key string) (string, error) {
	return get[string](ctx, s, key, String)
}

// StringList 回傳字串清單設定的值。
func (s *Store) StringList(ctx context.Context, key string) ([]string, error) {
	return get[[]string](ctx, s, key, StringList)
}

func get[T any](ctx context.Context, s *Store, key string, want Type) (T, error) {
	var zero T
	d, ok := s.reg.byKey[key]
	if !ok {
		return zero, fmt.Errorf("%w: %s", ErrUnknownSetting, key)
	}
	if d.Type != want {
		return zero, fmt.Errorf("setting %s is %v, not %v", key, d.Type, want)
	}
	v, err := s.Get(ctx, key)
	if err != nil {
		return zero, err
	}
	if v.Value == nil { // AllowNull
		return zero, nil
	}
	return v.Value.(T), nil // decode 依 Type 回傳對應的型別
}

// value 解析資料庫中的值。值不符合目前的定義時（例如升級後定義改變），
// 記錄警告並改用預設值，避免一筆舊資料讓整個功能無法運作。
func (s *Store) value(d *Definition, row db.Setting) Value {
	v, err := d.decode(row.Value)
	if err != nil {
		s.logger.Warn("stored setting is invalid; using default", "key", d.Key, "error", err)
		return Value{Key: d.Key, Value: d.Default}
	}
	return Value{Key: d.Key, Value: v, Modified: &row.Modified}
}
