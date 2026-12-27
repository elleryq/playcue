package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/secret"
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
	// Modified 是資料庫中的值最後寫入的時間；使用預設值時為 nil。
	// 唯讀設定的值由系統寫入（例如 migration），Modified 也不是 nil，
	// 因此不能用來判斷「使用者是否修改過」。
	Modified *time.Time
}

// IsDefault 回傳是否使用預設值（資料庫中沒有值）。唯讀設定見 Modified 的說明。
func (v Value) IsDefault() bool { return v.Modified == nil }

// Store 讀寫存在 PostgreSQL 中的執行期設定。
//
// 每次讀取都直接查詢資料庫，多個副本之間不需要同步快取。
type Store struct {
	reg    *Registry
	pool   *pgxpool.Pool
	keys   *secret.Keyring
	logger *slog.Logger

	// warned 記錄已經警告過的無效值（key → 原始 JSON），同一筆值只警告一次。
	mu     sync.Mutex
	warned map[string]string
}

// NewStore 建立 Store。keys 為 nil 時不能讀寫加密的設定。
func NewStore(reg *Registry, pool *pgxpool.Pool, keys *secret.Keyring, logger *slog.Logger) *Store {
	return &Store{reg: reg, pool: pool, keys: keys, logger: logger, warned: map[string]string{}}
}

// Registry 回傳設定的註冊表。
func (s *Store) Registry() *Registry { return s.reg }

// Get 回傳單一設定目前的值。
func (s *Store) Get(ctx context.Context, key string) (Value, error) {
	d, ok := s.reg.byKey[key]
	if !ok {
		return Value{}, fmt.Errorf("%w: %s", ErrUnknownSetting, key)
	}
	row, err := db.New(s.pool).GetSetting(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.resolve(d, nil)
	}
	if err != nil {
		return Value{}, fmt.Errorf("get setting %s: %w", key, err)
	}
	return s.resolve(d, &row)
}

// Bools 以一次查詢回傳多個布林設定的值，順序與 keys 相同；規則與 Bool 相同。
func (s *Store) Bools(ctx context.Context, keys ...string) ([]bool, error) {
	defs := make([]*Definition, len(keys))
	for i, key := range keys {
		d, ok := s.reg.byKey[key]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrUnknownSetting, key)
		}
		if d.Type != Bool {
			return nil, fmt.Errorf("setting %s is %v, not %v", key, d.Type, Bool)
		}
		defs[i] = d
	}
	rows, err := db.New(s.pool).GetSettings(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("get settings: %w", err)
	}
	stored := make(map[string]*db.Setting, len(rows))
	for i := range rows {
		stored[rows[i].Key] = &rows[i]
	}
	out := make([]bool, len(keys))
	for i, d := range defs {
		v, err := s.resolve(d, stored[d.Key])
		if err != nil {
			return nil, err
		}
		if v.Value != nil { // AllowNull
			out[i] = v.Value.(bool)
		}
	}
	return out, nil
}

// resolve 回傳設定的值：row 為 nil（沒有修改過）時是預設值。
func (s *Store) resolve(d *Definition, row *db.Setting) (Value, error) {
	if row == nil {
		return Value{Key: d.Key, Value: cloneValue(d.Default)}, nil
	}
	if d.Encrypted {
		v, err := s.decrypt(d, row.Value)
		if err != nil {
			s.warnInvalid(d, row.Value, err)
			return Value{}, fmt.Errorf("stored setting %s is invalid: %w", d.Key, err)
		}
		return Value{Key: d.Key, Value: v, Modified: &row.Modified}, nil
	}
	if d.NoFallback {
		if _, err := d.decode(row.Value); err != nil {
			s.warnInvalid(d, row.Value, err)
			return Value{}, fmt.Errorf("stored setting %s is invalid: %w", d.Key, err)
		}
	}
	return s.value(d, *row), nil
}

// secretRef 是加密的設定綁定的欄位。
func secretRef(key string) secret.Ref { return secret.Ref{Type: "setting", ID: key, Field: "value"} }

// isEmpty 回傳值是否為 null 或空字串；加密的設定沒有值時不加密。
func isEmpty(v any) bool { return v == nil || v == "" }

// isPlaceholder 回傳輸入是否為表示「不變」的 secret.Placeholder。
func isPlaceholder(raw json.RawMessage) bool {
	var v string
	return json.Unmarshal(raw, &v) == nil && v == secret.Placeholder
}

// decrypt 解密並驗證加密的設定。錯誤不包含值的內容。
func (s *Store) decrypt(d *Definition, raw json.RawMessage) (any, error) {
	var stored *string
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, secret.ErrDecrypt
	}
	if stored != nil && *stored != "" {
		plain, err := s.keys.Decrypt(secretRef(d.Key), *stored)
		if err != nil {
			return nil, err
		}
		raw = plain
	}
	v, err := d.decode(raw)
	if err != nil {
		return nil, errors.New("decrypted value does not match the definition")
	}
	return v, nil
}

// Reencrypt 在 secret.Rotate 的交易中以第一把金鑰重新加密所有加密的設定，回傳修改的數量。
// 有任何值無法處理時回傳列出全部設定的錯誤（不包含值），呼叫端要 rollback。
func (s *Store) Reencrypt(ctx context.Context, tx pgx.Tx) (int, error) {
	q := db.New(tx)
	rows, err := q.LockSettings(ctx)
	if err != nil {
		return 0, fmt.Errorf("list settings: %w", err)
	}
	n := 0
	var errs []error
	for _, row := range rows {
		d, registered := s.reg.byKey[row.Key]
		if registered && !d.Encrypted {
			continue
		}
		var value any
		if err := json.Unmarshal(row.Value, &value); err != nil {
			return 0, fmt.Errorf("setting %s: %w", row.Key, err)
		}
		stored, _ := value.(string)
		// 沒有註冊的設定（例如其他版本寫入的）是密文時也要重新加密；加密的設定只有沒有值時可以略過，明文或
		// 不認得的版本由下面的解密回報錯誤。
		if isEmpty(value) || (!registered && !secret.IsCiphertext(stored)) {
			continue
		}
		out, changed, err := s.keys.Reencrypt(secretRef(row.Key), stored)
		if err != nil {
			errs = append(errs, fmt.Errorf("setting %s: %w", row.Key, err))
			continue
		}
		if !changed {
			continue
		}
		b, err := json.Marshal(out)
		if err != nil {
			return 0, err
		}
		if err := q.ReplaceSettingCiphertext(ctx, db.ReplaceSettingCiphertextParams{Key: row.Key, Value: b}); err != nil {
			return 0, fmt.Errorf("setting %s: %w", row.Key, err)
		}
		n++
	}
	return n, errors.Join(errs...)
}

// List 依註冊順序回傳設定目前的值；category 為空字串時回傳全部。加密的設定有值時是
// secret.Placeholder，不解密。NoFallback 的設定不合格時是資料庫中原本的內容，型別不一定符合定義。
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
		if !ok {
			out = append(out, Value{Key: d.Key, Value: cloneValue(d.Default)})
			continue
		}
		out = append(out, s.value(d, row))
	}
	return out, nil
}

// Set 同 Update，在自己的交易中執行，操作者是系統。
func (s *Store) Set(ctx context.Context, values map[string]json.RawMessage) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.Update(ctx, tx, nil, values) })
}

// Check 檢查 values 能不能寫入，不能時回傳列出所有錯誤的 ValidationError。Update 也會檢查。
func (s *Store) Check(values map[string]json.RawMessage) error {
	_, err := s.prepare(values)
	return err
}

// prepare 檢查並解析 values。不修改的（加密的設定是 secret.Placeholder）不在結果中。
func (s *Store) prepare(values map[string]json.RawMessage) (map[string]any, error) {
	invalid := ValidationError{}
	out := make(map[string]any, len(values))
	for key, raw := range values {
		d, ok := s.reg.byKey[key]
		switch {
		case !ok:
			invalid[key] = ErrUnknownSetting.Error()
		case d.ReadOnly:
			invalid[key] = ErrReadOnly.Error()
		case d.Encrypted && isPlaceholder(raw):
			// 不變；不經過 Check，它不是實際的值。
		default:
			v, err := d.decode(raw)
			if err == nil && d.CheckSet != nil {
				err = d.CheckSet(v)
			}
			if err != nil {
				invalid[key] = err.Error()
				continue
			}
			out[key] = v
		}
	}
	if len(invalid) > 0 {
		return nil, invalid
	}
	return out, nil
}

// Update 在交易 tx 中修改多個設定。任一個設定驗證失敗時，全部都不修改，並回傳列出所有錯誤的
// ValidationError。加密的設定是 secret.Placeholder 時不修改它。
//
// 與目前的值相同的設定不寫入，改為預設值的設定則刪除資料列，所以資料庫中只有與預設值不同的設定。每個改變的
// 設定各有一筆稽核紀錄；actor 是操作者，nil 表示系統。
func (s *Store) Update(ctx context.Context, tx pgx.Tx, actor *int64, values map[string]json.RawMessage) error {
	next, err := s.prepare(values)
	if err != nil || len(next) == 0 {
		return err
	}
	// 寫入重新 marshal 的值，而不是原始輸入，確保存進資料庫的是正規化的 JSON。加密會鎖住金鑰的登記，要在
	// 鎖住設定之前。
	encoded := make(map[string]json.RawMessage, len(next))
	for key, v := range next {
		b, err := json.Marshal(v)
		if err == nil && s.reg.byKey[key].Encrypted && !isEmpty(v) {
			var c string
			if c, err = s.keys.Encrypt(ctx, tx, secretRef(key), b); err == nil {
				b, err = json.Marshal(c)
			}
		}
		if err != nil {
			return fmt.Errorf("set setting %s: %w", key, err)
		}
		encoded[key] = b
	}
	q := db.New(tx)
	current, err := s.lockCurrent(ctx, q, slices.Collect(maps.Keys(next)))
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(next)) {
		cur, v := current[key], next[key]
		same := cur.valid && reflect.DeepEqual(cur.value, v)
		var err error
		switch {
		case reflect.DeepEqual(v, s.reg.byKey[key].Default):
			// 改為預設值與恢復預設值相同：不保存，不列為修改過的。
			if cur.stored {
				err = q.DeleteSetting(ctx, key)
			}
		case !same:
			err = q.UpsertSetting(ctx, db.UpsertSettingParams{Key: key, Value: encoded[key]})
		}
		if err != nil {
			return fmt.Errorf("set setting %s: %w", key, err)
		}
		if same {
			continue
		}
		if err := s.record(ctx, tx, actor, key, cur.value, v); err != nil {
			return err
		}
	}
	return nil
}

// current 是資料庫中目前的值。
type current struct {
	value  any
	stored bool // 有資料列，不是預設值
	// valid 為 false 表示資料庫中的值不合格：value 是原本的內容，加密的設定則是 secret.Placeholder。
	valid bool
}

// lockCurrent 等其他修改設定的交易結束，鎖住 keys 的資料列並回傳目前的值；加密的設定是明文。
func (s *Store) lockCurrent(ctx context.Context, q *db.Queries, keys []string) (map[string]current, error) {
	if err := q.LockSettingWrites(ctx); err != nil {
		return nil, fmt.Errorf("lock settings: %w", err)
	}
	rows, err := q.LockSettingsByKey(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("lock settings: %w", err)
	}
	out := make(map[string]current, len(keys))
	for _, key := range keys {
		out[key] = current{value: cloneValue(s.reg.byKey[key].Default), valid: true}
	}
	for _, row := range rows {
		d := s.reg.byKey[row.Key]
		c := current{stored: true, valid: true}
		if d.Encrypted {
			if c.value, err = s.decrypt(d, row.Value); err != nil {
				c.value, c.valid = secret.Placeholder, false
			}
		} else if c.value, err = d.decode(row.Value); err != nil {
			c.valid = false
			if err := json.Unmarshal(row.Value, &c.value); err != nil {
				return nil, fmt.Errorf("setting %s: %w", row.Key, err)
			}
		}
		out[row.Key] = c
	}
	return out, nil
}

// record 記錄一個設定的修改：操作一律是 update，changes 是 {設定名稱: [舊, 新]}，恢復預設值時新的值是預設值。
// 紀錄沒有所屬的組織與使用者，只有 superuser 與 Platform Auditor 看得到。加密的設定只記下有修改。
func (s *Store) record(ctx context.Context, tx pgx.Tx, actor *int64, key string, before, after any) error {
	if s.reg.byKey[key].Encrypted {
		before, after = masked(before), masked(after)
	}
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: audit.Update, Object: audit.Object{Type: audit.TypeSetting, Name: key}, Changes: audit.Changes{key: [2]any{before, after}},
	})
}

// masked 以 secret.Placeholder 取代加密的設定的值；沒有值時不變。
func masked(v any) any {
	if isEmpty(v) {
		return v
	}
	return secret.Placeholder
}

// Reset 同 Clear，在自己的交易中執行，操作者是系統。
func (s *Store) Reset(ctx context.Context, keys ...string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.Clear(ctx, tx, nil, keys...) })
}

// Clear 在交易 tx 中讓設定回到預設值。值有改變的設定各有一筆稽核紀錄，見 Update。
func (s *Store) Clear(ctx context.Context, tx pgx.Tx, actor *int64, keys ...string) error {
	for _, key := range keys {
		d, ok := s.reg.byKey[key]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUnknownSetting, key)
		}
		if d.ReadOnly {
			return fmt.Errorf("%w: %s", ErrReadOnly, key)
		}
	}
	q := db.New(tx)
	current, err := s.lockCurrent(ctx, q, keys)
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(current)) {
		cur := current[key]
		if !cur.stored {
			continue
		}
		if err := q.DeleteSetting(ctx, key); err != nil {
			return fmt.Errorf("reset setting %s: %w", key, err)
		}
		def := s.reg.byKey[key].Default
		if cur.valid && reflect.DeepEqual(cur.value, def) {
			continue
		}
		if err := s.record(ctx, tx, actor, key, cur.value, def); err != nil {
			return err
		}
	}
	return nil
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

// Object 回傳 Object 設定的值，其中的數字為 float64。
func (s *Store) Object(ctx context.Context, key string) (map[string]any, error) {
	return get[map[string]any](ctx, s, key, Object)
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
// 改用預設值，避免一筆舊資料讓整個功能無法運作；同一筆值只警告一次。NoFallback 的設定見 List。
//
// 加密的設定不解密，有值時是 secret.Placeholder。
func (s *Store) value(d *Definition, row db.Setting) Value {
	if d.Encrypted {
		v := Value{Key: d.Key, Value: secret.Placeholder, Modified: &row.Modified}
		var stored any
		if json.Unmarshal(row.Value, &stored) == nil && isEmpty(stored) {
			v.Value = stored
		}
		return v
	}
	v, err := d.decode(row.Value)
	if err != nil {
		s.warnInvalid(d, row.Value, err)
		var stored any
		if d.NoFallback && json.Unmarshal(row.Value, &stored) == nil {
			return Value{Key: d.Key, Value: stored, Modified: &row.Modified}
		}
		return Value{Key: d.Key, Value: cloneValue(d.Default)}
	}
	return Value{Key: d.Key, Value: v, Modified: &row.Modified}
}

func (s *Store) warnInvalid(d *Definition, raw json.RawMessage, err error) {
	key := d.Key
	msg := "stored setting is invalid; using default until it is changed or reset"
	if d.NoFallback || d.Encrypted {
		msg = "stored setting is invalid; operations that need it fail until it is changed or reset"
	}
	s.mu.Lock()
	seen := s.warned[key] == string(raw)
	s.warned[key] = string(raw)
	s.mu.Unlock()
	if !seen {
		s.logger.Warn(msg, "key", key, "error", err)
	}
}
