package render

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// Metadata 是 OPTIONS 的回應，對應 AWX 的 awx.api.metadata.Metadata
// （DRF SimpleMetadata 的延伸）。欄位順序與 AWX 相同。
//
// AWX 另外依 view 加上 related_search_fields 與 object_roles，
// 等有對應的功能（跨關聯搜尋、舊的角色 API）時再加入。
type Metadata struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Renders     []string `json:"renders"`
	Parses      []string `json:"parses"`
	// Actions 是 Actions（AWX）或 SimpleActions（DRF 的 SimpleMetadata）；nil 時不輸出。
	Actions      any      `json:"actions,omitempty"`
	Types        []string `json:"types,omitempty"`
	SearchFields []string `json:"search_fields,omitempty"`
	MaxPageSize  int      `json:"max_page_size,omitempty"`
}

// Actions 是 metadata 中各方法（GET、POST、PUT）可用的欄位：方法 → 欄位名稱 → 欄位資訊。
// 與 DRF 不同，AWX 也會列出 GET。
//
// endpoint 只需填寫完整的 FieldInfo；輸出時會依方法做與 AWX
// Metadata.determine_actions 相同的後處理（見 MarshalJSON）。
type Actions map[string]map[string]FieldInfo

// FieldInfo 描述一個欄位，對應 AWX Metadata.get_field_info。
// 型別名稱沿用 AWX：string、integer、boolean、choice、id、json、object、
// datetime、list、nested object 等。
type FieldInfo struct {
	Type      string
	Required  bool
	Hidden    bool
	ReadOnly  bool
	WriteOnly bool
	Label     string
	HelpText  string
	MinLength *int
	MaxLength *int
	MinValue  *int64
	MaxValue  *int64
	Category  string
	// CategorySlug 是設定的分類（settings/<slug>/）。
	CategorySlug string
	// Filterable 表示可以用在列表的查詢參數；nil 表示不輸出。
	Filterable *bool
	// HasDefault 為 true 時輸出 Default（可以是 nil，輸出為 null）。
	HasDefault bool
	Default    any
	// Choices 是 [value, display name] 的清單；nil 表示不輸出，空的 slice 輸出 []。
	Choices [][2]any
}

// fieldJSON 是 FieldInfo 的輸出格式，key 的順序與 AWX get_field_info 相同。
type fieldJSON struct {
	Type         string           `json:"type"`
	Required     *bool            `json:"required,omitempty"`
	Hidden       bool             `json:"hidden"`
	ReadOnly     *bool            `json:"read_only,omitempty"`
	Label        string           `json:"label,omitempty"`
	HelpText     string           `json:"help_text,omitempty"`
	MinLength    *int             `json:"min_length,omitempty"`
	MaxLength    *int             `json:"max_length,omitempty"`
	MinValue     *int64           `json:"min_value,omitempty"`
	MaxValue     *int64           `json:"max_value,omitempty"`
	Category     string           `json:"category,omitempty"`
	CategorySlug string           `json:"category_slug,omitempty"`
	Filterable   *bool            `json:"filterable,omitempty"`
	Default      *json.RawMessage `json:"default,omitempty"`
	Choices      *[][2]any        `json:"choices,omitempty"`
	WriteOnly    *bool            `json:"write_only,omitempty"`
}

// MarshalJSON 依方法輸出欄位，規則與 AWX Metadata.determine_actions 相同：
//
//   - GET：不輸出 required、read_only、default、min_length、max_length；
//     write_only 的欄位整個省略。
//   - POST、PUT：read_only 的欄位整個省略；其餘欄位輸出 required 與 read_only。
//
// AWX 對有 attach 的 view 會在 POST 保留 id，等有 sublist 的 attach 時再處理。
func (a Actions) MarshalJSON() ([]byte, error) {
	out := make(map[string]map[string]fieldJSON, len(a))
	for method, fields := range a {
		m := make(map[string]fieldJSON, len(fields))
		for name, f := range fields {
			j, ok, err := f.forMethod(method)
			if err != nil {
				return nil, fmt.Errorf("field %s: %w", name, err)
			}
			if ok {
				m[name] = j
			}
		}
		out[method] = m
	}
	return json.Marshal(out)
}

// forMethod 回傳欄位在 method 下的輸出；ok 為 false 表示這個方法不列出此欄位。
func (f FieldInfo) forMethod(method string) (j fieldJSON, ok bool, err error) {
	j = fieldJSON{
		Type:         f.Type,
		Hidden:       f.Hidden,
		Label:        f.Label,
		HelpText:     f.HelpText,
		MinValue:     f.MinValue,
		MaxValue:     f.MaxValue,
		Category:     f.Category,
		CategorySlug: f.CategorySlug,
		Filterable:   f.Filterable,
	}
	if f.Choices != nil {
		j.Choices = &f.Choices
	}
	if f.WriteOnly {
		j.WriteOnly = new(true)
	}

	if method == http.MethodGet {
		return j, !f.WriteOnly, nil
	}
	if f.ReadOnly {
		return fieldJSON{}, false, nil
	}
	j.Required = new(f.Required)
	j.ReadOnly = new(false)
	j.MinLength = f.MinLength
	j.MaxLength = f.MaxLength
	if f.HasDefault {
		b, err := json.Marshal(f.Default)
		if err != nil {
			return fieldJSON{}, false, err
		}
		raw := json.RawMessage(b)
		j.Default = &raw
	}
	return j, true, nil
}
