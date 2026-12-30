package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Type 是設定值的型別。
type Type int

// 設定值的型別。值在資料庫中以 JSON 儲存。
const (
	Bool       Type = iota + 1 // bool
	Int                        // int64
	String                     // string
	StringList                 // []string
	Object                     // map[string]any，其中的數字為 float64
)

func (t Type) String() string {
	switch t {
	case Bool:
		return "boolean"
	case Int:
		return "integer"
	case String:
		return "string"
	case StringList:
		return "list"
	case Object:
		return "nested object"
	default:
		return fmt.Sprintf("Type(%d)", int(t))
	}
}

// Category 是設定的分類，對應 /api/v2/settings/<slug>/。
type Category struct {
	Slug string // 例如 "system"、"jobs"
	Name string // 顯示名稱，例如 "System"
}

// Definition 定義一個執行期設定。
type Definition struct {
	Key      string // 名稱，大寫加底線，盡量沿用 AWX 的名稱
	Category string // Category.Slug
	Type     Type
	Default  any // 必須符合 Type；AllowNull 時可為 nil
	Label    string
	Help     string

	// ReadOnly 的設定不能以 Store.Set／Store.Reset 修改。值由系統寫入資料庫
	// （例如 migration 產生的 INSTALL_UUID），沒有資料列時使用 Default。
	ReadOnly bool
	// AllowNull 允許值為 null。
	AllowNull bool
	// Min、Max 限制 Int 的範圍。
	Min, Max *int64
	// Choices 限制 String 的值。
	Choices []string
	// Check 在型別之後檢查值（傳入的是 Type 對應的 Go 值），例如 Object 的內容；nil 表示不檢查。
	// 寫入與讀取資料庫中的值都會檢查，所以要接受之後的版本可能加入的內容（例如 Object 的其他 key），
	// 否則滾動升級或回退時，舊版會把新版寫入的值視為不合格。
	Check func(v any) error
	// CheckSet 只在 Store.Set 時、Check 之後檢查，例如拒絕不認得的 key；nil 表示不檢查。
	CheckSet func(v any) error
	// NoFallback 為 true 時，資料庫中的值不合格時 Store.Get 回傳錯誤，不改用預設值：給預設值是最寬鬆的
	// 安全設定使用，避免管理者設定的限制失效後自動放寬。Store.List 顯示資料庫中原本的值，讓人看得出需要修正。
	NoFallback bool
	// Encrypted 的設定加密後存入資料庫（ADR 0043）。只能是 String，預設值必須是空字串或 nil。
	// 無法解密時 Store.Get 回傳錯誤，不改用預設值；Store.List 只回傳 secret.Placeholder。
	Encrypted bool
}

// message 是值不合格的說明，由 API 原樣回傳給使用者，格式沿用 DRF。
type message string

func (m message) Error() string { return string(m) }

var keyPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// Registry 保存所有設定的定義。註冊完成後可以同時被多個 goroutine 讀取，
// 但 Register 不可與讀取同時進行。
type Registry struct {
	categories []Category
	defs       []*Definition
	byKey      map[string]*Definition
}

// NewRegistry 建立空的註冊表。
func NewRegistry() *Registry {
	return &Registry{byKey: map[string]*Definition{}}
}

// RegisterCategory 註冊分類。
func (r *Registry) RegisterCategory(c Category) error {
	if c.Slug == "" || c.Name == "" {
		return errors.New("settings: category slug and name are required")
	}
	if r.category(c.Slug) != nil {
		return fmt.Errorf("settings: category %q already registered", c.Slug)
	}
	r.categories = append(r.categories, c)
	return nil
}

// Register 註冊設定。分類必須先註冊，預設值必須通過驗證。
func (r *Registry) Register(d Definition) error {
	if !keyPattern.MatchString(d.Key) {
		return fmt.Errorf("settings: invalid key %q", d.Key)
	}
	if _, ok := r.byKey[d.Key]; ok {
		return fmt.Errorf("settings: %s already registered", d.Key)
	}
	if r.category(d.Category) == nil {
		return fmt.Errorf("settings: %s: unknown category %q", d.Key, d.Category)
	}
	if d.Type < Bool || d.Type > Object {
		return fmt.Errorf("settings: %s: invalid type %v", d.Key, d.Type)
	}
	if d.Min != nil || d.Max != nil {
		if d.Type != Int {
			return fmt.Errorf("settings: %s: min and max only apply to integers", d.Key)
		}
	}
	if len(d.Choices) > 0 && d.Type != String {
		return fmt.Errorf("settings: %s: choices only apply to strings", d.Key)
	}
	if d.Encrypted && (d.Type != String || len(d.Choices) > 0 || (d.Default != nil && d.Default != "")) {
		return fmt.Errorf("settings: %s: encrypted settings must be strings without choices and an empty default", d.Key)
	}
	raw, err := json.Marshal(d.Default)
	if err != nil {
		return fmt.Errorf("settings: %s: marshal default: %w", d.Key, err)
	}
	def, err := d.decode(raw)
	if err != nil {
		return fmt.Errorf("settings: %s: invalid default: %w", d.Key, err)
	}
	d.Default = def
	d = d.clone() // 不與呼叫端共用 Choices、Min、Max
	r.defs = append(r.defs, &d)
	r.byKey[d.Key] = &d
	return nil
}

// MustRegister 與 Register 相同，但失敗時 panic。用於套件初始化時註冊固定的設定。
func (r *Registry) MustRegister(defs ...Definition) {
	for _, d := range defs {
		if err := r.Register(d); err != nil {
			panic(err)
		}
	}
}

// Lookup 回傳設定的定義。
func (r *Registry) Lookup(key string) (Definition, bool) {
	d, ok := r.byKey[key]
	if !ok {
		return Definition{}, false
	}
	return d.clone(), true
}

// Categories 依註冊順序回傳所有分類。
func (r *Registry) Categories() []Category {
	return slices.Clone(r.categories)
}

// Definitions 依註冊順序回傳設定；category 為空字串時回傳全部。
func (r *Registry) Definitions(category string) []Definition {
	var out []Definition
	for _, d := range r.defs {
		if category == "" || d.Category == category {
			out = append(out, d.clone())
		}
	}
	return out
}

func (r *Registry) category(slug string) *Category {
	for i := range r.categories {
		if r.categories[i].Slug == slug {
			return &r.categories[i]
		}
	}
	return nil
}

// decode 依定義解析並驗證 JSON 值，回傳對應的 Go 值（見 [Type]）。
//
// Object 內的數字依 encoding/json 的慣例解析成 float64。
func (d *Definition) decode(raw json.RawMessage) (any, error) {
	// 只接受單一個完整的 JSON 值，例如 `3600]` 或 `1 2` 都視為錯誤。
	if !json.Valid(raw) {
		return nil, errors.New("invalid JSON")
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if d.AllowNull {
			return nil, nil
		}
		return nil, message("This field may not be null.")
	}
	v, err := d.decodeValue(raw)
	if err != nil {
		return nil, err
	}
	// PostgreSQL 的 jsonb 不接受 \u0000。
	if containsNUL(v) {
		return nil, message("Null characters are not allowed.")
	}
	if d.Check != nil {
		if err := d.Check(v); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (d *Definition) decodeValue(raw json.RawMessage) (any, error) {
	switch d.Type {
	case Bool:
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, message("Must be a valid boolean.")
		}
		return v, nil
	case Int:
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, message("A valid integer is required.")
		}
		if d.Min != nil && v < *d.Min {
			return nil, message(fmt.Sprintf("Ensure this value is greater than or equal to %d.", *d.Min))
		}
		if d.Max != nil && v > *d.Max {
			return nil, message(fmt.Sprintf("Ensure this value is less than or equal to %d.", *d.Max))
		}
		return v, nil
	case String:
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, message("Not a valid string.")
		}
		if len(d.Choices) > 0 && !slices.Contains(d.Choices, v) {
			return nil, message(fmt.Sprintf("%q is not a valid choice.", v))
		}
		return v, nil
	case StringList:
		var items []*string
		if err := json.Unmarshal(raw, &items); err != nil || slices.Contains(items, nil) {
			return nil, message("Expected a list of strings.")
		}
		v := make([]string, len(items))
		for i, s := range items {
			v[i] = *s
		}
		return v, nil
	case Object:
		var v map[string]any
		if err := json.Unmarshal(raw, &v); err != nil || v == nil {
			return nil, message("Expected a dictionary of items.")
		}
		return v, nil
	default:
		return nil, fmt.Errorf("unsupported type %v", d.Type)
	}
}

// containsNUL 回傳解析後的值中，是否有字串（含 map 的 key）包含 NUL 字元。
func containsNUL(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case []string:
		return slices.ContainsFunc(v, func(s string) bool { return strings.ContainsRune(s, 0) })
	case []any:
		return slices.ContainsFunc(v, containsNUL)
	case map[string]any:
		for k, e := range v {
			if strings.ContainsRune(k, 0) || containsNUL(e) {
				return true
			}
		}
	}
	return false
}

// cloneValue 深層複製解析後的值，避免呼叫端修改到註冊表中的預設值。
func cloneValue(v any) any {
	switch v := v.(type) {
	case []string:
		return slices.Clone(v)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = cloneValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = cloneValue(e)
		}
		return out
	default:
		return v // bool、int64、float64、string、nil 都是值型別
	}
}

// clone 深層複製定義，讓 Lookup 與 Definitions 回傳的內容可以安全修改。
func (d *Definition) clone() Definition {
	c := *d
	c.Default = cloneValue(d.Default)
	c.Choices = slices.Clone(d.Choices)
	if d.Min != nil {
		c.Min = new(*d.Min)
	}
	if d.Max != nil {
		c.Max = new(*d.Max)
	}
	return c
}
