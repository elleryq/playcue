package render

// Metadata 是 OPTIONS 的回應，對應 AWX 的 awx.api.metadata.Metadata
// （DRF SimpleMetadata 的延伸）。欄位順序與 AWX 相同。
//
// AWX 另外依 view 加上 types、search_fields、related_search_fields、
// object_roles、max_page_size，等有對應的資源時再加入。
type Metadata struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Renders     []string `json:"renders"`
	Parses      []string `json:"parses"`
	Actions     Actions  `json:"actions,omitempty"`
}

// Actions 是 metadata 中各方法（GET、POST、PUT）可用的欄位，方法 → 欄位名稱 → 欄位資訊。
// 與 DRF 不同，AWX 也會列出 GET。
type Actions map[string]map[string]FieldInfo

// FieldInfo 描述一個欄位，對應 AWX Metadata.get_field_info 的輸出。
// 型別名稱沿用 AWX：string、integer、boolean、choice、id、json、object、
// datetime、list、nested object 等。
type FieldInfo struct {
	Type      string `json:"type"`
	Required  bool   `json:"required"`
	Hidden    bool   `json:"hidden"`
	ReadOnly  *bool  `json:"read_only,omitempty"`
	Label     string `json:"label,omitempty"`
	HelpText  string `json:"help_text,omitempty"`
	MinLength *int   `json:"min_length,omitempty"`
	MaxLength *int   `json:"max_length,omitempty"`
	MinValue  *int64 `json:"min_value,omitempty"`
	MaxValue  *int64 `json:"max_value,omitempty"`
	// Filterable 表示可以用在列表的查詢參數。
	Filterable *bool `json:"filterable,omitempty"`
	// Default 是預設值；nil 表示沒有預設值。
	Default any `json:"default,omitempty"`
	// Choices 是 [value, display name] 的清單，與 AWX 相同。
	Choices  [][2]any `json:"choices,omitempty"`
	Category string   `json:"category,omitempty"`
}
