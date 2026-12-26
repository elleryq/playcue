package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// maxVariables 是變數原文的長度上限（位元組）。
const maxVariables = 1 << 20

// ParseVariables 解析 YAML 或 JSON 物件的變數，空字串是空的物件。與 AWX 的 parse_yaml_or_json 相同，先以 JSON
// 解析，失敗時再以 YAML 解析。數字保留為 json.Number，不失去精確度。
//
// ansible 以 PyYAML（YAML 1.1）讀取變數，所以沒有引號的值依 PyYAML 的規則判斷型別，例如 yes 是 true、0644 是八進位。
// 無法以 JSON 表示的值（日期、.nan、!vault 等 tag）是錯誤。
func ParseVariables(s string) (map[string]any, error) {
	if len(s) > maxVariables {
		return nil, fmt.Errorf("variables exceed the maximum size of %d bytes", maxVariables)
	}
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
	if len(doc.Content) == 0 {
		return map[string]any{}, nil
	}
	c := converter{limit: expandedSize(len(s)), active: map[*yaml.Node]bool{}}
	v, err := c.value(doc.Content[0], 0)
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

// maxDepth 是展開 alias 之後巢狀的層數上限。
const maxDepth = 1000

// expandedSize 是長度為 n 的原文展開 alias 之後的大小上限：沒有上限時，很小的內容可以展開成無法放進記憶體的大小。
func expandedSize(n int) int { return 64<<10 + 10*n }

// converter 把 yaml.Node 轉成與 parseJSON 相同的型別。不使用 yaml 套件的 Decode：它以兩兩比較檢查重複的 key，
// 時間是 key 數的平方，對 alias 的限制也只看節點數，不看展開後的大小。
type converter struct {
	size, limit int
	active      map[*yaml.Node]bool // 正在展開的 anchor，用來發現循環
}

// add 累計展開後的大小，每個節點至少算 1。
func (c *converter) add(n *yaml.Node) error {
	if c.size += len(n.Value) + 1; c.size > c.limit {
		return errors.New("variables are too large after expanding aliases")
	}
	return nil
}

func (c *converter) value(n *yaml.Node, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("line %d: exceeded the maximum nesting depth", n.Line)
	}
	if err := c.add(n); err != nil {
		return nil, err
	}
	kinds := map[yaml.Kind]string{yaml.MappingNode: "!!map", yaml.SequenceNode: "!!seq"}
	if tag := n.ShortTag(); n.Style&yaml.TaggedStyle != 0 && n.Kind != yaml.ScalarNode && tag != kinds[n.Kind] {
		return nil, fmt.Errorf("line %d: tag %s is not supported", n.Line, tag)
	}
	switch n.Kind {
	case yaml.AliasNode:
		if c.active[n.Alias] {
			return nil, fmt.Errorf("line %d: anchor %s contains itself", n.Line, n.Value)
		}
		return c.value(n.Alias, depth+1)
	case yaml.ScalarNode:
		return scalar(n)
	case yaml.SequenceNode:
		c.active[n] = true
		defer delete(c.active, n)
		out := make([]any, len(n.Content))
		for i, x := range n.Content {
			var err error
			if out[i], err = c.value(x, depth+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	case yaml.MappingNode:
		c.active[n] = true
		defer delete(c.active, n)
		return c.mapping(n, depth)
	}
	return nil, fmt.Errorf("line %d: unexpected node", n.Line)
}

// mapping 轉換 mapping。merge key（<<）的內容不蓋過 mapping 自己的 key，列出多個時前面的優先，同 PyYAML。重複的
// key 是錯誤。
func (c *converter) mapping(n *yaml.Node, depth int) (map[string]any, error) {
	out := make(map[string]any, len(n.Content)/2)
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind == yaml.ScalarNode && k.Style == 0 && k.Value == "<<" {
			merges = append(merges, v)
			continue
		}
		kv, err := c.value(k, depth+1)
		if err != nil {
			return nil, err
		}
		key, err := keyString(kv)
		if err != nil {
			return nil, err
		}
		if _, ok := out[key]; ok {
			return nil, fmt.Errorf("line %d: key %q is already defined", k.Line, key)
		}
		if out[key], err = c.value(v, depth+1); err != nil {
			return nil, err
		}
	}
	for _, m := range merges {
		v, err := c.value(m, depth+1)
		if err != nil {
			return nil, err
		}
		list, ok := v.([]any)
		if !ok {
			list = []any{v}
		}
		for _, v := range list {
			from, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("line %d: expected a mapping for merging, but found %s", m.Line, typeName(v))
			}
			for key, x := range from {
				if _, ok := out[key]; !ok {
					out[key] = x
				}
			}
		}
	}
	return out, nil
}

// keyString 把 key 轉成字串，同 Python 的 json.dumps。
func keyString(k any) (string, error) {
	switch k := k.(type) {
	case nil:
		return "null", nil
	case bool:
		return strconv.FormatBool(k), nil
	case json.Number:
		return k.String(), nil
	case string:
		return k, nil
	}
	return "", &notJSONError{"keys must be scalars"}
}

// scalar 依 PyYAML 的規則取出 n 的值。沒有引號、也沒有 tag 時以內容判斷型別。
func scalar(n *yaml.Node) (any, error) {
	s, tag := n.Value, "!!str"
	switch {
	case n.Style&yaml.TaggedStyle != 0:
		tag = n.ShortTag()
	case n.Style != 0: // 有引號，或是 | 與 >
	case reNull.MatchString(s):
		tag = "!!null"
	case reBool.MatchString(s):
		tag = "!!bool"
	case reInt.MatchString(s):
		tag = "!!int"
	case reFloat.MatchString(s):
		tag = "!!float"
	case reTime.MatchString(s):
		return nil, &notJSONError{fmt.Sprintf("line %d: %s is a date; quote it to use a string", n.Line, s)}
	}
	var v any
	var err error
	switch tag {
	case "!!str":
		return s, nil
	case "!!null":
		return nil, nil
	case "!!bool":
		if !reBool.MatchString(s) {
			err = errors.New("invalid boolean")
		}
		l := strings.ToLower(s)
		v = l == "yes" || l == "true" || l == "on"
	case "!!int":
		v, err = pythonInt(s)
	case "!!float":
		v, err = pythonFloat(s)
	default:
		err = fmt.Errorf("tag %s is not supported", tag)
	}
	if _, ok := errors.AsType[*notJSONError](err); ok {
		return nil, &notJSONError{fmt.Sprintf("line %d: %v", n.Line, err)}
	}
	if err != nil {
		return nil, fmt.Errorf("line %d: %w", n.Line, err)
	}
	return v, nil
}

// maxDigits 是整數的長度上限，同 Python 的 sys.int_info.default_max_str_digits。
const maxDigits = 4300

// pythonInt 是 PyYAML 的 construct_yaml_int：0b、0x、0 開頭的八進位、以 : 分隔的六十進位。
func pythonInt(s string) (json.Number, error) {
	if len(s) > maxDigits {
		return "", errors.New("integer is too long")
	}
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
	v := new(big.Int)
	for part := range strings.SplitSeq(s, ":") {
		n, ok := new(big.Int).SetString(part, base)
		if !ok {
			return "", errors.New("invalid integer")
		}
		v.Add(v.Mul(v, big.NewInt(60)), n)
	}
	if neg {
		v.Neg(v)
	}
	return json.Number(v.String()), nil
}

// pythonFloat 是 PyYAML 的 construct_yaml_float。結果保留為浮點數的形式（1.0），同 Python。
func pythonFloat(s string) (json.Number, error) {
	text := strings.ToLower(strings.ReplaceAll(s, "_", ""))
	neg := strings.HasPrefix(text, "-")
	text = strings.TrimLeft(text, "+-")
	var v float64
	for part := range strings.SplitSeq(text, ":") {
		if part == ".inf" || part == ".nan" {
			return "", &notJSONError{s + " is not a JSON number"}
		}
		f, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return "", errors.New("invalid number")
		}
		v = v*60 + f
	}
	if neg {
		v = -v
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", &notJSONError{s + " is not a JSON number"}
	}
	if !bytes.ContainsAny(b, ".e") {
		b = append(b, ".0"...)
	}
	return json.Number(b), nil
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
