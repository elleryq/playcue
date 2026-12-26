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
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
// secret.Placeholder，不解密。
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

// Set 在同一個交易中修改多個設定。任一個設定驗證失敗時，全部都不修改，
// 並回傳列出所有錯誤的 ValidationError。加密的設定是 secret.Placeholder 時不修改它。
func (s *Store) Set(ctx context.Context, values map[string]json.RawMessage) error {
	invalid := ValidationError{}
	// 寫入重新 marshal 的值，而不是原始輸入，確保存進資料庫的是正規化的 JSON。
	encoded := make(map[string]json.RawMessage, len(values))
	var encrypt []string // encoded 中要加密的設定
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
			b, err := json.Marshal(v)
			if err != nil {
				invalid[key] = err.Error()
				continue
			}
			if d.Encrypted && !isEmpty(v) {
				encrypt = append(encrypt, key)
			}
			encoded[key] = b
		}
	}
	if len(invalid) > 0 {
		return invalid
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		// 加密會鎖住金鑰的登記，要在鎖住設定的資料列之前。
		for _, key := range encrypt {
			c, err := s.keys.Encrypt(ctx, tx, secretRef(key), encoded[key])
			if err != nil {
				return fmt.Errorf("set setting %s: %w", key, err)
			}
			if encoded[key], err = json.Marshal(c); err != nil {
				return fmt.Errorf("set setting %s: %w", key, err)
			}
		}
		// 依名稱排序，多個交易同時修改時以相同順序取得 row lock。
		for _, key := range slices.Sorted(maps.Keys(encoded)) {
			if err := q.UpsertSetting(ctx, db.UpsertSettingParams{Key: key, Value: encoded[key]}); err != nil {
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
// 改用預設值，避免一筆舊資料讓整個功能無法運作；同一筆值只警告一次。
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
