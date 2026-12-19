package audit

import (
	"fmt"
	"reflect"
	"slices"
)

// Changes 是紀錄中的欄位：建立與刪除是 {欄位: 值}，修改是 {欄位: [舊, 新]}。敏感欄位的值一律是 nil。
type Changes map[string]any

// Field 是要記錄的一個欄位；Get 取出寫入紀錄的值，型別要能轉成 JSON。
type Field[T any] struct {
	Name string
	Get  func(T) any
}

// Schema 宣告一種物件要記錄的欄位，以 Define 建立。
type Schema[T any] struct {
	typ       string
	fields    []Field[T]
	sensitive []string
}

// sensitive 是各物件類型的敏感欄位（物件類型 → 欄位），只在套件初始化時由 Define 寫入。
var sensitive = map[string][]string{}

// Define 宣告物件類型 typ 要記錄的欄位，只能在初始化套件層級的變數時呼叫。
//
// secrets 是敏感欄位（密碼等）：它們沒有 Get，任何情況都拿不到值，只能以 Created 與 Updated 的 changed
// 參數記下「有修改」，輸出時由 API 遮蔽（Sensitive）。
func Define[T any](typ string, fields []Field[T], secrets ...string) *Schema[T] {
	if _, dup := sensitive[typ]; dup {
		panic("audit: " + typ + " is already defined")
	}
	sensitive[typ] = secrets
	return &Schema[T]{typ: typ, fields: fields, sensitive: secrets}
}

// Sensitive 回傳 typ 的 field 是否為敏感欄位，輸出時要以遮蔽的字串取代。
func Sensitive(typ, field string) bool { return slices.Contains(sensitive[typ], field) }

// Values 回傳 v 所有欄位的值，給刪除與建立的紀錄使用；secrets 是建立時有設定的敏感欄位。
func (s *Schema[T]) Values(v T, secrets ...string) Changes {
	c := make(Changes, len(s.fields)+len(secrets))
	for _, f := range s.fields {
		c[f.Name] = f.Get(v)
	}
	for _, name := range secrets {
		s.mustSensitive(name)
		c[name] = nil
	}
	return c
}

// Diff 回傳 before 與 after 不同的欄位；secrets 是有修改的敏感欄位。沒有任何改變時是空的，呼叫端不記錄。
func (s *Schema[T]) Diff(before, after T, secrets ...string) Changes {
	c := Changes{}
	for _, f := range s.fields {
		if a, b := f.Get(before), f.Get(after); !reflect.DeepEqual(a, b) {
			c[f.Name] = [2]any{a, b}
		}
	}
	for _, name := range secrets {
		s.mustSensitive(name)
		c[name] = [2]any{}
	}
	return c
}

func (s *Schema[T]) mustSensitive(name string) {
	if !slices.Contains(s.sensitive, name) {
		panic(fmt.Sprintf("audit: %s.%s is not declared as sensitive", s.typ, name))
	}
}
