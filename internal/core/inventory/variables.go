package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ParseVariables 解析 YAML 或 JSON 物件的變數，空字串是空的物件。與 AWX 的 parse_yaml_or_json 相同，先以 JSON
// 解析，失敗時再以 YAML 解析。數字保留為 json.Number，不失去精確度。
//
// ansible 以 PyYAML（YAML 1.1）讀取變數，所以沒有引號的值依 PyYAML 的規則判斷型別，例如 yes 是 true、0644 是八進位。
// 無法以 JSON 表示的值（日期、.nan、!vault 等 tag）是錯誤。
func ParseVariables(s string) (map[string]any, error) {
	if strings.TrimSpace(s) == "" || s == `""` {
		return map[string]any{}, nil
	}
	v, jsonErr := parseJSON(s)
	if jsonErr == nil {
		return v, nil
	}
	v, yamlErr := parseYAML(s)
	if yamlErr == nil {
		return v, nil
	}
	if _, ok := errors.AsType[*notJSONError](yamlErr); ok {
		return nil, fmt.Errorf("Variables not compatible with JSON standard (error: %w)", yamlErr) //nolint:staticcheck // ST1005：訊息同 AWX
	}
	return nil, fmt.Errorf("Cannot parse as JSON (error: %w) or YAML (error: %w).", jsonErr, yamlErr) //nolint:staticcheck // ST1005：訊息同 AWX
}

// notJSONError 表示內容是合法的 YAML，但有無法以 JSON 表示的值。
type notJSONError struct{ msg string }

func (e *notJSONError) Error() string { return e.msg }

func notDictionary(typ string) error {
	return fmt.Errorf("Input type `%s` is not a dictionary", typ) //nolint:staticcheck // ST1005：訊息同 AWX
}

func parseJSON(s string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("extra data after the value")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, notDictionary(typeName(v))
	}
	return m, nil
}

func parseYAML(s string) (map[string]any, error) {
	dec := yaml.NewDecoder(strings.NewReader(s))
	var doc yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return map[string]any{}, nil // 只有註解
	} else if err != nil {
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); err == nil {
		return nil, errors.New("expected a single document in the stream")
	} else if !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := resolve(&doc); err != nil {
		return nil, err
	}
	// 由 yaml 套件展開 alias 與 merge key，它會擋下展開後過大的內容。
	var v any
	if err := doc.Decode(&v); err != nil {
		return nil, err
	}
	v, err := jsonValue(v)
	if err != nil {
		return nil, err
	}
	switch v := v.(type) {
	case nil: // "---"
		return map[string]any{}, nil
	case map[string]any:
		return v, nil
	default:
		return nil, notDictionary(typeName(v))
	}
}

// PyYAML 的 Resolver 判斷沒有引號的值的型別的規則。
var (
	reBool  = regexp.MustCompile(`^(?:yes|Yes|YES|no|No|NO|true|True|TRUE|false|False|FALSE|on|On|ON|off|Off|OFF)$`)
	reNull  = regexp.MustCompile(`^(?:~|null|Null|NULL|)$`)
	reInt   = regexp.MustCompile(`^(?:[-+]?0b[0-1_]+|[-+]?0[0-7_]+|[-+]?(?:0|[1-9][0-9_]*)|[-+]?0x[0-9a-fA-F_]+|[-+]?[1-9][0-9_]*(?::[0-5]?[0-9])+)$`)
	reFloat = regexp.MustCompile(`^(?:[-+]?(?:[0-9][0-9_]*)\.[0-9_]*(?:[eE][-+][0-9]+)?|\.[0-9][0-9_]*(?:[eE][-+][0-9]+)?|[-+]?[0-9][0-9_]*(?::[0-5]?[0-9])+\.[0-9_]*|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN))$`)
	reTime  = regexp.MustCompile(`^(?:\d{4}-\d\d-\d\d|\d{4}-\d\d?-\d\d?(?:[Tt]|[ \t]+)\d\d?:\d\d:\d\d(?:\.\d*)?(?:[ \t]*(?:Z|[-+]\d\d?(?::\d\d)?))?)$`)
)

// resolve 依 PyYAML 的規則改寫 n 之下沒有引號的值。alias 指向的內容只處理一次。
func resolve(n *yaml.Node) error {
	tag := n.ShortTag()
	if n.Style&yaml.TaggedStyle != 0 {
		switch tag {
		case "!!str", "!!int", "!!float", "!!bool", "!!null", "!!map", "!!seq":
		default:
			return fmt.Errorf("line %d: tag %s is not supported", n.Line, tag)
		}
	} else if n.Kind == yaml.ScalarNode && n.Style == 0 && tag != "!!merge" {
		if err := resolvePlain(n); err != nil {
			return err
		}
	}
	for _, c := range n.Content {
		if err := resolve(c); err != nil {
			return err
		}
	}
	return nil
}

func resolvePlain(n *yaml.Node) error {
	s := n.Value
	switch {
	case reNull.MatchString(s):
		n.Tag = "!!null"
	case reBool.MatchString(s):
		n.Tag = "!!bool"
		switch strings.ToLower(s) {
		case "yes", "true", "on":
			n.Value = "true"
		default:
			n.Value = "false"
		}
	case reInt.MatchString(s):
		i, err := pythonInt(s)
		if err != nil {
			return fmt.Errorf("line %d: %w", n.Line, err)
		}
		n.Tag, n.Value = "!!int", strconv.FormatInt(i, 10)
	case reFloat.MatchString(s):
		f, err := pythonFloat(s)
		if err != nil {
			return fmt.Errorf("line %d: %w", n.Line, err)
		}
		if math.IsInf(f, 0) || math.IsNaN(f) {
			return &notJSONError{fmt.Sprintf("line %d: %s is not a JSON number", n.Line, s)}
		}
		n.Tag, n.Value = "!!float", strconv.FormatFloat(f, 'g', -1, 64)
	case reTime.MatchString(s):
		return &notJSONError{fmt.Sprintf("line %d: %s is a date; quote it to use a string", n.Line, s)}
	default:
		n.Tag = "!!str"
	}
	return nil
}

var errIntRange = errors.New("integer is out of range; quote it to use a string")

// pythonInt 是 PyYAML 的 construct_yaml_int：0b、0x、0 開頭的八進位、以 : 分隔的六十進位。
func pythonInt(s string) (int64, error) {
	s = strings.ReplaceAll(s, "_", "")
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimLeft(s, "+-")
	base := 10
	switch {
	case s == "0":
	case strings.HasPrefix(s, "0b"):
		s, base = s[2:], 2
	case strings.HasPrefix(s, "0x"):
		s, base = s[2:], 16
	case strings.HasPrefix(s, "0"):
		base = 8
	}
	var v int64
	for part := range strings.SplitSeq(s, ":") {
		n, err := strconv.ParseInt(part, base, 64)
		if err != nil || v > (math.MaxInt64-n)/60 {
			return 0, errIntRange
		}
		v = v*60 + n
	}
	if neg {
		v = -v
	}
	return v, nil
}

// pythonFloat 是 PyYAML 的 construct_yaml_float。
func pythonFloat(s string) (float64, error) {
	s = strings.ToLower(strings.ReplaceAll(s, "_", ""))
	sign := 1.0
	if strings.HasPrefix(s, "-") {
		sign = -1
	}
	s = strings.TrimLeft(s, "+-")
	switch s {
	case ".inf":
		return math.Inf(int(sign)), nil
	case ".nan":
		return math.NaN(), nil
	}
	var v float64
	for part := range strings.SplitSeq(s, ":") {
		f, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, errors.New("invalid number")
		}
		v = v*60 + f
	}
	return sign * v, nil
}

// jsonValue 把 yaml 套件的結果轉成與 parseJSON 相同的型別。不是字串的 key 同 Python 的 json.dumps 轉成字串。
func jsonValue(v any) (any, error) {
	switch v := v.(type) {
	case nil, bool, string:
		return v, nil
	case int, int64, uint64:
		return json.Number(fmt.Sprint(v)), nil
	case float64:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, &notJSONError{"number is not a JSON number"}
		}
		if !bytes.ContainsAny(b, ".e") {
			b = append(b, ".0"...) // 保留為浮點數，同 Python
		}
		return json.Number(b), nil
	case []any:
		for i := range v {
			x, err := jsonValue(v[i])
			if err != nil {
				return nil, err
			}
			v[i] = x
		}
		return v, nil
	case map[string]any:
		for k := range v {
			x, err := jsonValue(v[k])
			if err != nil {
				return nil, err
			}
			v[k] = x
		}
		return v, nil
	case map[any]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			k, err := jsonValue(k)
			if err != nil {
				return nil, err
			}
			var key string
			switch k := k.(type) {
			case nil:
				key = "null"
			case bool:
				key = strconv.FormatBool(k)
			case json.Number:
				key = k.String()
			case string:
				key = k
			default:
				return nil, &notJSONError{"keys must be scalars"}
			}
			if out[key], err = jsonValue(x); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return nil, &notJSONError{fmt.Sprintf("%T is not a JSON value", v)}
}

// typeName 是 v 在 Python 中的型別名稱。
func typeName(v any) string {
	switch v := v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case json.Number:
		if strings.ContainsAny(v.String(), ".eE") {
			return "float"
		}
		return "int"
	case []any:
		return "list"
	}
	return "dict"
}
