package inventory

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseVariables(t *testing.T) {
	for in, want := range map[string]string{
		"":                             `{}`,
		"  \n":                         `{}`,
		`""`:                           `{}`,
		"---":                          `{}`,
		"---\n# x\n":                   `{}`,
		"{}":                           `{}`,
		`{"a": 12345678901234567890}`:  `{"a":12345678901234567890}`,
		`{"a": 1.0, "b": [null, "x"]}`: `{"a":1.0,"b":[null,"x"]}`,
		"a: yes\nb: Off\nc: 'yes'":     `{"a":true,"b":false,"c":"yes"}`,
		// PyYAML 的規則：o 不是八進位的前綴，沒有正負號的指數不是浮點數。
		"a: 0644\nb: 0o644\nc: 089\nd: 0x1F":                              `{"a":420,"b":"0o644","c":"089","d":31}`,
		"a: 1e3\nb: 1.5e+3\nc: 1.0\nd: 1_000":                             `{"a":"1e3","b":1500.0,"c":1.0,"d":1000}`,
		"a: 22:30\nb: 1.2.3\nc: ~\nd:":                                    `{"a":1350,"b":"1.2.3","c":null,"d":null}`,
		"a: !!str 1\nb: \"2024-01-01\"":                                   `{"a":"1","b":"2024-01-01"}`,
		"1: a\ntrue: b":                                                   `{"1":"a","true":"b"}`,
		"x: &x {a: 1}\ny:\n  <<: *x\n  b: 2":                              `{"x":{"a":1},"y":{"a":1,"b":2}}`,
		"a: 9223372036854775808\nb: -0b11":                                `{"a":9223372036854775808,"b":-3}`,
		"a: !!bool yes\nb: !!float 1":                                     `{"a":true,"b":1.0}`,
		"x: &x {a: 1, b: 1}\ny: &y {b: 2, c: 2}\nz: {<<: [*x, *y], a: 0}": `{"x":{"a":1,"b":1},"y":{"b":2,"c":2},"z":{"a":0,"b":1,"c":2}}`,
		"a: |\n  {{ b }}\n":                                               `{"a":"{{ b }}\n"}`,
	} {
		v, err := ParseVariables(in)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if b, _ := json.Marshal(v); string(b) != want {
			t.Errorf("%q = %s, want %s", in, b, want)
		}
	}
	for in, msg := range map[string]string{
		"[1]":                   "Input type `list` is not a dictionary",
		"abc":                   "Input type `str` is not a dictionary",
		"a: [":                  "Cannot parse as JSON",
		"a: 1\na: 2":            "Cannot parse as JSON",
		"a: 1\n---\nb: 2":       "Cannot parse as JSON",
		"a: 2024-01-01":         "Variables not compatible with JSON standard",
		"a: .nan":               "Variables not compatible with JSON standard",
		"a: !vault |\n  x":      "tag !vault is not supported",
		"? [a, b]\n: 1":         "",
		"a: 1\n<<: 2":           "expected a mapping",
		"a: .inf":               "Variables not compatible with JSON standard",
		"a: &a [*a]":            "contains itself",
		"{\"a\": 1} {\"b\": 2}": "Cannot parse as JSON",
	} {
		if _, err := ParseVariables(in); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%q: err = %v, want %q", in, err, msg)
		}
	}
}

// 很小的內容不能展開成很大的結果，key 很多時的時間也不能是平方成長。
func TestVariablesLimits(t *testing.T) {
	for name, in := range map[string]string{
		"aliases":  "a: &a " + strings.Repeat("x", 10000) + "\nb: [" + strings.Repeat("*a,", 1000) + "]",
		"doubling": "a: &a [x, x]\n" + doubling(30),
		"size":     "a: " + strings.Repeat("x", maxVariables),
	} {
		if _, err := ParseVariables(in); err == nil || !strings.Contains(err.Error(), "variables") {
			t.Errorf("%s: err = %.200v", name, err)
		}
	}
	parse := func(n int) time.Duration {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "k%d: 1\n", i)
		}
		start := time.Now()
		if v, err := ParseVariables(b.String()); err != nil || len(v) != n {
			t.Errorf("%d keys = %d, %v", n, len(v), err)
		}
		return time.Since(start)
	}
	// 8 倍的 key：線性成長約 8 倍，平方成長約 64 倍。
	if small, large := parse(5000), parse(40000); large > 30*small {
		t.Errorf("5000 keys took %v, 40000 keys took %v", small, large)
	}
}

func doubling(n int) string {
	var b strings.Builder
	prev := "a"
	for i := range n {
		fmt.Fprintf(&b, "a%d: &a%d [*%s, *%s]\n", i, i, prev, prev)
		prev = fmt.Sprintf("a%d", i)
	}
	return b.String()
}
