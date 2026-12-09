package render

import (
	"bytes"
	"encoding/json"
	"slices"
)

// Field 是有名稱的欄位資訊，依 serializer 的欄位順序排列。
type Field struct {
	Name string
	Info FieldInfo
}

// FieldMap 把欄位清單轉成 Actions 使用的 map。
func FieldMap(fields []Field) map[string]FieldInfo {
	m := make(map[string]FieldInfo, len(fields))
	for _, f := range fields {
		m[f.Name] = f.Info
	}
	return m
}

// SimpleActions 是 DRF SimpleMetadata 的 actions：方法（POST 或 PUT）→ 依序排列的欄位。
// gateway API（django-ansible-base）使用這個格式，與 AWX 的 Actions 不同：
//
//   - 只有使用者有權限的寫入方法，沒有 GET。
//   - 唯讀欄位也列出（read_only 為 true），只寫的欄位與其他欄位相同。
//   - 欄位資訊的 key 依 SimpleMetadata.get_field_info 的順序：type、required、read_only、
//     label、help_text、min_length、max_length、min_value、max_value、choices。
//   - choices 是 [{"value": ..., "display_name": ...}]，唯讀欄位不輸出。
type SimpleActions map[string][]Field

// simpleFieldJSON 是 SimpleMetadata 的欄位資訊。
type simpleFieldJSON struct {
	Type      string         `json:"type"`
	Required  bool           `json:"required"`
	ReadOnly  bool           `json:"read_only"`
	Label     string         `json:"label,omitempty"`
	HelpText  string         `json:"help_text,omitempty"`
	MinLength *int           `json:"min_length,omitempty"`
	MaxLength *int           `json:"max_length,omitempty"`
	MinValue  *int64         `json:"min_value,omitempty"`
	MaxValue  *int64         `json:"max_value,omitempty"`
	Choices   []simpleChoice `json:"choices,omitempty"`
}

type simpleChoice struct {
	Value       any `json:"value"`
	DisplayName any `json:"display_name"`
}

// MarshalJSON 依欄位順序輸出；方法依名稱排序。
func (a SimpleActions) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	methods := make([]string, 0, len(a))
	for m := range a {
		methods = append(methods, m)
	}
	slices.Sort(methods)
	for i, m := range methods {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(m)
		b.Write(k)
		b.WriteString(":{")
		for j, f := range a[m] {
			if j > 0 {
				b.WriteByte(',')
			}
			k, _ := json.Marshal(f.Name)
			b.Write(k)
			b.WriteByte(':')
			v, err := json.Marshal(f.Info.simple())
			if err != nil {
				return nil, err
			}
			b.Write(v)
		}
		b.WriteByte('}')
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (f FieldInfo) simple() simpleFieldJSON {
	j := simpleFieldJSON{
		Type: f.Type, Required: f.Required && !f.ReadOnly, ReadOnly: f.ReadOnly,
		Label: f.Label, HelpText: f.HelpText,
		MinLength: f.MinLength, MaxLength: f.MaxLength, MinValue: f.MinValue, MaxValue: f.MaxValue,
	}
	if !f.ReadOnly {
		for _, c := range f.Choices {
			j.Choices = append(j.Choices, simpleChoice{Value: c[0], DisplayName: c[1]})
		}
	}
	return j
}
