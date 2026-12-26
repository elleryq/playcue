package credential

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/elleryq/playcue/internal/secret"
)

// Inputs 是 credential 的輸入：欄位 → 字串或布林值，機密欄位是明文。不可記錄。
type Inputs map[string]any

// String 不輸出內容。
func (Inputs) String() string { return "credential.Inputs" }

// GoString 不輸出內容。
func (i Inputs) GoString() string { return i.String() }

// LogValue 不輸出內容。
func (i Inputs) LogValue() slog.Value { return slog.StringValue(i.String()) }

// MarshalJSON 不輸出內容，含有 Inputs 的 struct 以 JSON 寫入 log 時也不會外洩；存放時由 seal 另外處理。
func (i Inputs) MarshalJSON() ([]byte, error) { return json.Marshal(i.String()) }

// InputError 是 inputs 的驗證錯誤。API 層轉成 400 的 {"inputs": ...}。
type InputError struct {
	// Fields 是個別欄位的錯誤。
	Fields map[string][]string
	// Message 是與個別欄位無關的錯誤，有值時沒有 Fields。
	Message string
}

func (e *InputError) Error() string {
	if e.Message != "" {
		return "invalid credential inputs: " + e.Message
	}
	return "invalid credential inputs: " + strings.Join(slices.Sorted(maps.Keys(e.Fields)), ", ")
}

// stored 回傳機密欄位的值是否以明文存放：沒有值，或啟動時詢問。
func (f *Field) stored(v any) bool { return v == "" || f.asks(v) }

// asks 回傳 v 是否表示啟動時詢問。
func (f *Field) asks(v any) bool { return f.AskAtRuntime && v == ask }

// merge 把請求中的 secret.Placeholder 換成目前的值 cur；cur 是 nil 或沒有這個欄位時是錯誤。
func merge(d Definition, in, cur Inputs) (Inputs, error) {
	out := maps.Clone(in)
	for _, f := range d.Fields {
		if !f.Secret || in[f.ID] != secret.Placeholder {
			continue
		}
		v, ok := cur[f.ID]
		if !ok {
			return nil, &InputError{Message: secret.Placeholder + " is a reserved keyword, and cannot be used for " + f.ID + "."}
		}
		out[f.ID] = v
	}
	return out, nil
}

// validate 依類型的欄位檢查輸入，規則與訊息沿用 AWX 的 CredentialInputField。Required 不在這裡檢查。
func validate(d Definition, in Inputs) error {
	for _, name := range slices.Sorted(maps.Keys(in)) {
		if d.field(name) == nil {
			return &InputError{Message: fmt.Sprintf("Additional properties are not allowed ('%s' was unexpected)", name)}
		}
	}
	errs := map[string][]string{}
	for _, f := range d.Fields {
		if v, ok := in[f.ID]; ok {
			if msg := f.check(v); msg != "" {
				errs[f.ID] = []string{msg}
			}
		}
	}
	if d.field("ssh_key_unlock") != nil && errs["ssh_key_data"] == nil && errs["ssh_key_unlock"] == nil {
		key, _ := in["ssh_key_data"].(string)
		unlock, _ := in["ssh_key_unlock"].(string)
		encrypted := false
		if key != "" {
			encrypted, _ = parseSSHKey(key) // 已經檢查過格式
		}
		switch {
		case encrypted && unlock == "":
			errs["ssh_key_unlock"] = []string{"must be set when SSH key is encrypted."}
		case key != "" && !encrypted && unlock != "":
			errs["ssh_key_unlock"] = []string{"should not be set when SSH key is not encrypted."}
		}
	}
	if len(errs) > 0 {
		return &InputError{Fields: errs}
	}
	return nil
}

// check 回傳 v 不符合欄位的型別或格式時的訊息，沒有錯誤時是空字串。
func (f *Field) check(v any) string {
	s, isString := v.(string)
	_, isBool := v.(bool)
	switch {
	case f.Type == typeString && !isString && f.Secret:
		return "secret values must be of type string" // 不輸出值
	case f.Type == typeString && !isString, f.Type == typeBoolean && !isBool:
		return fmt.Sprintf("%s is not of type '%s'", pythonRepr(v), f.Type)
	case strings.ContainsRune(s, 0):
		return "Null characters are not allowed."
	case f.Format == formatVaultID && strings.Contains(s, "@"):
		return "@ is not an allowed character"
	case f.Format == formatSSHKey && s != "":
		if _, err := parseSSHKey(s); err != nil {
			return err.Error()
		}
	}
	return ""
}

// pythonRepr 是 jsonschema 的訊息中的值。
func pythonRepr(v any) string {
	switch v := v.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return "'" + v + "'"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "value"
	}
	return string(b)
}
