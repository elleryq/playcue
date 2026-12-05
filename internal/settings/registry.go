package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// Type 是設定值的型別。
type Type int

// 設定值的型別。值在資料庫中以 JSON 儲存。
const (
	Bool       Type = iota + 1 // bool
	Int                        // int64
	String                     // string
	StringList                 // []string
	Object                     // map[string]any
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

	// ReadOnly 的設定不能經由 API 修改，值永遠是 Default。
	ReadOnly bool
	// AllowNull 允許值為 null。
	AllowNull bool
	// Min、Max 限制 Int 的範圍。
	Min, Max *int64
	// Choices 限制 String 的值。
	Choices []string
}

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
	raw, err := json.Marshal(d.Default)
	if err != nil {
		return fmt.Errorf("settings: %s: marshal default: %w", d.Key, err)
	}
	def, err := d.decode(raw)
	if err != nil {
		return fmt.Errorf("settings: %s: invalid default: %w", d.Key, err)
	}
	d.Default = def
	d.Choices = slices.Clone(d.Choices)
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
	return *d, true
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
			out = append(out, *d)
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

// decode 依定義解析並驗證 JSON 值，回傳對應的 Go 值。
func (d *Definition) decode(raw json.RawMessage) (any, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if d.AllowNull {
			return nil, nil
		}
		return nil, errors.New("this field may not be null")
	}
	switch d.Type {
	case Bool:
		var v bool
		if err := strictUnmarshal(raw, &v); err != nil {
			return nil, errors.New("must be a valid boolean")
		}
		return v, nil
	case Int:
		var v int64
		if err := strictUnmarshal(raw, &v); err != nil {
			return nil, errors.New("a valid integer is required")
		}
		if d.Min != nil && v < *d.Min {
			return nil, fmt.Errorf("ensure this value is greater than or equal to %d", *d.Min)
		}
		if d.Max != nil && v > *d.Max {
			return nil, fmt.Errorf("ensure this value is less than or equal to %d", *d.Max)
		}
		return v, nil
	case String:
		var v string
		if err := strictUnmarshal(raw, &v); err != nil {
			return nil, errors.New("not a valid string")
		}
		if len(d.Choices) > 0 && !slices.Contains(d.Choices, v) {
			return nil, fmt.Errorf("%q is not a valid choice", v)
		}
		return v, nil
	case StringList:
		var v []string
		if err := strictUnmarshal(raw, &v); err != nil {
			return nil, errors.New("expected a list of strings")
		}
		if v == nil {
			v = []string{}
		}
		return v, nil
	case Object:
		var v map[string]any
		if err := strictUnmarshal(raw, &v); err != nil || v == nil {
			return nil, errors.New("expected a dictionary of items")
		}
		return v, nil
	default:
		return nil, fmt.Errorf("unsupported type %v", d.Type)
	}
}

// strictUnmarshal 解析單一 JSON 值，不接受多餘的內容。
func strictUnmarshal(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("unexpected data after value")
	}
	return nil
}
