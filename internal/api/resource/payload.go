package resource

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/elleryq/playcue/internal/api/render"
)

// maxBodyBytes 是請求內容的上限。
const maxBodyBytes = 10 << 20

// Payload 是建立或更新物件的請求內容，以 DRF serializer 的規則取出與驗證欄位。
//
// 各取值方法在欄位有錯時記錄錯誤並回傳 ok 為 false；取完所有欄位後以 Err
// 取得累積的 *ValidationError。沒有出現在請求中的欄位不會取出（ok 為 false），
// 呼叫端應保留原本的值；Partial（PATCH）時不檢查 Required。
type Payload struct {
	// Partial 表示部分更新（PATCH），不檢查必填欄位。
	Partial bool

	raw      map[string]json.RawMessage
	fields   map[string][]string
	nonField []string
}

// NewPayload 以已解析的欄位建立 Payload，主要給測試與內部呼叫使用。
func NewPayload(raw map[string]json.RawMessage, partial bool) *Payload {
	if raw == nil {
		raw = map[string]json.RawMessage{}
	}
	return &Payload{Partial: partial, raw: raw}
}

// Has 回傳請求中是否有這個欄位。
func (p *Payload) Has(name string) bool {
	_, ok := p.raw[name]
	return ok
}

// Names 依名稱的順序回傳請求中所有的欄位。
func (p *Payload) Names() []string { return slices.Sorted(maps.Keys(p.raw)) }

// Empty 回傳請求內容是否沒有任何欄位（DRF 的 not request.data）。
func (p *Payload) Empty() bool { return len(p.raw) == 0 }

// Raw 回傳欄位原始的 JSON，給需要自行解析的欄位使用。
func (p *Payload) Raw(name string) (json.RawMessage, bool) {
	v, ok := p.raw[name]
	return v, ok
}

// Object 回傳整個請求內容的 JSON 物件，給內容本身就是值的端點使用（例如 variable_data/）。
// 字串中的跳脫字元以一般的形式輸出，數字保持原樣。
func (p *Payload) Object() (json.RawMessage, error) {
	v := make(map[string]any, len(p.raw))
	for name, raw := range p.raw {
		v[name] = decode(raw)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSpace(b.Bytes()), err
}

// Set 以 v 取代（或加入）欄位的值，例如 AWX 的子端點把父物件的 id 放進請求內容（parent_key）。
// v 必須可以轉成 JSON。
func (p *Payload) Set(name string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic("resource: Payload.Set: " + err.Error())
	}
	p.raw[name] = b
}

// AddError 記錄一個欄位錯誤。
func (p *Payload) AddError(field, msg string) {
	if p.fields == nil {
		p.fields = map[string][]string{}
	}
	p.fields[field] = append(p.fields[field], msg)
}

// AddNonFieldError 記錄一個不屬於特定欄位的錯誤。
func (p *Payload) AddNonFieldError(msg string) { p.nonField = append(p.nonField, msg) }

// HasError 回傳這個欄位是否已經有錯誤。
func (p *Payload) HasError(field string) bool { return len(p.fields[field]) > 0 }

// Err 回傳累積的錯誤；沒有錯誤時為 nil。
func (p *Payload) Err() error {
	if len(p.fields) == 0 && len(p.nonField) == 0 {
		return nil
	}
	return &ValidationError{Fields: p.fields, NonField: p.nonField}
}

// present 處理欄位不存在、必填與 null。回傳 ok 為 false 表示沒有值可以取。
func (p *Payload) present(name string, required, allowNull bool) (raw json.RawMessage, isNull, ok bool) {
	raw, exists := p.raw[name]
	if !exists {
		if required && !p.Partial {
			p.AddError(name, "This field is required.")
		}
		return nil, false, false
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if !allowNull {
			p.AddError(name, "This field may not be null.")
			return nil, true, false
		}
		return nil, true, true
	}
	return raw, false, true
}

// StringField 是字串欄位的規則，對應 DRF 的 CharField。
type StringField struct {
	Required   bool
	AllowBlank bool
	// MaxLength 為 0 表示不限制。
	MaxLength int
	// KeepWhitespace 為 true 時不去掉前後的空白（DRF 預設會去掉）。
	KeepWhitespace bool
	// NullAsEmpty 為 true 時 null 視為空字串（AWX 的 CharNullField）。
	NullAsEmpty bool
}

// String 取出字串欄位。數字會轉成字串（與 DRF 相同），null（NullAsEmpty 除外）、布林值、
// 物件與陣列是錯誤。
func (p *Payload) String(name string, f StringField) (string, bool) {
	raw, isNull, ok := p.present(name, f.Required, f.NullAsEmpty)
	if !ok {
		return "", false
	}
	if isNull {
		raw = json.RawMessage(`""`)
	}
	return p.stringValue(name, raw, f)
}

// NullableString 取出可以是 null 的字串欄位（DRF 的 allow_null=True）；null 時回傳 nil。
func (p *Payload) NullableString(name string, f StringField) (*string, bool) {
	raw, isNull, ok := p.present(name, f.Required, true)
	if !ok || isNull {
		return nil, ok
	}
	s, ok := p.stringValue(name, raw, f)
	if !ok {
		return nil, false
	}
	return &s, true
}

func (p *Payload) stringValue(name string, raw json.RawMessage, f StringField) (string, bool) {
	var s string
	switch v := decode(raw).(type) {
	case string:
		s = v
	case json.Number:
		s = v.String()
	default:
		p.AddError(name, "Not a valid string.")
		return "", false
	}
	if strings.ContainsRune(s, 0) {
		// DRF CharField 預設的 ProhibitNullCharactersValidator。
		p.AddError(name, "Null characters are not allowed.")
		return "", false
	}
	if !f.KeepWhitespace {
		s = strings.TrimSpace(s)
	}
	if s == "" && !f.AllowBlank {
		p.AddError(name, "This field may not be blank.")
		return "", false
	}
	if f.MaxLength > 0 && utf8.RuneCountInString(s) > f.MaxLength {
		p.AddError(name, fmt.Sprintf("Ensure this field has no more than %d characters.", f.MaxLength))
		return "", false
	}
	return s, true
}

// IntField 是整數欄位的規則，對應 DRF 的 IntegerField。
type IntField struct {
	Required bool
	Min, Max *int64
}

// reDecimal 對應 DRF IntegerField 的 re_decimal：去掉結尾的 .0。
var reDecimal = regexp.MustCompile(`\.0*\s*$`)

// Int 取出整數欄位。接受整數與整數形式的字串（例如 "5"、5.0）。
func (p *Payload) Int(name string, f IntField) (int64, bool) {
	raw, _, ok := p.present(name, f.Required, false)
	if !ok {
		return 0, false
	}
	var s string
	switch v := decode(raw).(type) {
	case string:
		s = v
	case json.Number:
		s = v.String()
	default:
		p.AddError(name, "A valid integer is required.")
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(reDecimal.ReplaceAllString(s, "")), 10, 64)
	if err != nil {
		p.AddError(name, "A valid integer is required.")
		return 0, false
	}
	if f.Min != nil && n < *f.Min {
		p.AddError(name, fmt.Sprintf("Ensure this value is greater than or equal to %d.", *f.Min))
		return 0, false
	}
	if f.Max != nil && n > *f.Max {
		p.AddError(name, fmt.Sprintf("Ensure this value is less than or equal to %d.", *f.Max))
		return 0, false
	}
	return n, true
}

// BoolField 是布林欄位的規則，對應 DRF 的 BooleanField。
type BoolField struct {
	Required bool
	// NullAsFalse 為 true 時 null、空字串與 "null" 視為 false（AWX 的 BooleanNullField）。
	NullAsFalse bool
}

// Bool 取出布林欄位，接受的值與 DRF 的 BooleanField 相同（true、"yes"、"on"、1 等）。
func (p *Payload) Bool(name string, f BoolField) (bool, bool) {
	raw, isNull, ok := p.present(name, f.Required, f.NullAsFalse)
	if !ok {
		return false, false
	}
	if isNull {
		return false, true
	}
	switch v := decode(raw).(type) {
	case bool:
		return v, true
	case string:
		if f.NullAsFalse {
			// DRF BooleanField 的 NULL_VALUES（allow_null 時視為 None，AWX 再轉成 false）。
			switch v {
			case "", "null", "Null", "NULL":
				return false, true
			}
		}
		switch v {
		case "t", "T", "y", "Y", "yes", "Yes", "YES", "true", "True", "TRUE", "on", "On", "ON", "1":
			return true, true
		case "f", "F", "n", "N", "no", "No", "NO", "false", "False", "FALSE", "off", "Off", "OFF", "0":
			return false, true
		}
	case json.Number:
		if f, err := v.Float64(); err == nil && (f == 0 || f == 1) {
			return f == 1, true
		}
	}
	p.AddError(name, "Must be a valid boolean.")
	return false, false
}

// RefField 是關聯欄位（外鍵）的規則，對應 DRF 的 PrimaryKeyRelatedField。
type RefField struct {
	Required  bool
	AllowNull bool
}

// Ref 取出關聯物件的 id；null 時回傳 nil。物件是否存在由呼叫端檢查，
// 不存在時以 RefNotFound 記錄錯誤。
func (p *Payload) Ref(name string, f RefField) (*int64, bool) {
	raw, isNull, ok := p.present(name, f.Required, f.AllowNull)
	if !ok || isNull {
		return nil, ok
	}
	n, ok := p.pk(name, decode(raw))
	if !ok {
		return nil, false
	}
	return &n, true
}

// Refs 取出必填的關聯物件 id 的清單（DRF 的 PrimaryKeyRelatedField(many=True)），可以是空的。與 DRF
// 相同，只回報第一個不正確的項目。
func (p *Payload) Refs(name string) ([]int64, bool) {
	raw, _, ok := p.present(name, true, false)
	if !ok {
		return nil, false
	}
	items, ok := decode(raw).([]any)
	if !ok {
		p.AddError(name, fmt.Sprintf("Expected a list of items but got type %q.", PythonType(raw)))
		return nil, false
	}
	ids := make([]int64, len(items))
	for i, v := range items {
		if ids[i], ok = p.pk(name, v); !ok {
			return nil, false
		}
	}
	return ids, true
}

// pk 把 JSON 值轉成關聯物件的 id；不是整數時記錄錯誤。
func (p *Payload) pk(name string, v any) (int64, bool) {
	var s string
	switch v := v.(type) {
	case json.Number:
		s = v.String()
	case string:
		s = v
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		p.AddError(name, fmt.Sprintf("Incorrect type. Expected pk value, received %s.", pythonType(v)))
		return 0, false
	}
	return n, true
}

// RefNotFound 記錄關聯物件不存在的錯誤，訊息與 DRF 相同。
func (p *Payload) RefNotFound(name string, id int64) {
	p.AddError(name, fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id))
}

// decode 解析一個 JSON 值；數字保留為 json.Number。raw 已經是合法的 JSON。
func decode(raw json.RawMessage) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	_ = dec.Decode(&v)
	return v
}

// PythonType 回傳 JSON 值 raw 在 Python 中的型別名稱，給自行解析欄位的資源組成錯誤訊息。
func PythonType(raw json.RawMessage) string { return pythonType(decode(raw)) }

// pythonType 回傳 JSON 值在 Python 中的型別名稱，用在與 DRF 相同的錯誤訊息。
func pythonType(v any) string {
	switch v := v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case json.Number:
		if f, err := v.Float64(); err == nil && f == math.Trunc(f) && !strings.ContainsAny(v.String(), ".eE") {
			return "int"
		}
		return "float"
	case []any:
		return "list"
	default:
		return "dict"
	}
}

// readPayload 讀取請求內容，行為與 DRF 的 JSONParser 相同。失敗時已寫出回應，回傳 nil。
func (a *API) readPayload(w http.ResponseWriter, r *http.Request, partial bool) *Payload {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			render.JSON(w, http.StatusRequestEntityTooLarge, render.Detail{Detail: "Request body is too large."})
			return nil
		}
		render.BadRequest(w, "Failed to read request body.")
		return nil
	}
	// 沒有內容時與 DRF 相同，視為空的物件。
	if len(body) == 0 {
		return NewPayload(nil, partial)
	}
	ct := r.Header.Get("Content-Type")
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != render.MediaTypeJSON {
		render.UnsupportedMediaType(w, ct)
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	err = dec.Decode(&v)
	if err == nil {
		if _, tokErr := dec.Token(); !errors.Is(tokErr, io.EOF) {
			err = errors.New("extra data after JSON value")
		}
	}
	if err != nil {
		render.BadRequest(w, "JSON parse error - "+err.Error())
		return nil
	}
	if _, ok := v.(map[string]any); !ok {
		render.ValidationErrors(w, a.NonFieldErrorsKey, nil,
			[]string{fmt.Sprintf("Invalid data. Expected a dictionary, but got %s.", pythonType(v))})
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		render.BadRequest(w, "JSON parse error - "+err.Error())
		return nil
	}
	return NewPayload(raw, partial)
}
