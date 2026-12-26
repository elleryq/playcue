package inventory

import (
	"encoding/json"
	"strings"
	"testing"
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
		"a: 0644\nb: 0o644\nc: 089\nd: 0x1F":  `{"a":420,"b":"0o644","c":"089","d":31}`,
		"a: 1e3\nb: 1.5e+3\nc: 1.0\nd: 1_000": `{"a":"1e3","b":1500.0,"c":1.0,"d":1000}`,
		"a: 22:30\nb: 1.2.3\nc: ~\nd:":        `{"a":1350,"b":"1.2.3","c":null,"d":null}`,
		"a: !!str 1\nb: \"2024-01-01\"":       `{"a":"1","b":"2024-01-01"}`,
		"1: a\ntrue: b":                       `{"1":"a","true":"b"}`,
		"x: &x {a: 1}\ny:\n  <<: *x\n  b: 2":  `{"x":{"a":1},"y":{"a":1,"b":2}}`,
		"a: |\n  {{ b }}\n":                   `{"a":"{{ b }}\n"}`,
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
		"[1]":                     "Input type `list` is not a dictionary",
		"abc":                     "Input type `str` is not a dictionary",
		"a: [":                    "Cannot parse as JSON",
		"a: 1\na: 2":              "Cannot parse as JSON",
		"a: 1\n---\nb: 2":         "Cannot parse as JSON",
		"a: 2024-01-01":           "Variables not compatible with JSON standard",
		"a: .nan":                 "Variables not compatible with JSON standard",
		"a: !vault |\n  x":        "tag !vault is not supported",
		"a: 99999999999999999999": "out of range",
		"? [a, b]\n: 1":           "",
		"a: &a [*a]":              "",
		"{\"a\": 1} {\"b\": 2}":   "Cannot parse as JSON",
	} {
		if _, err := ParseVariables(in); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%q: err = %v, want %q", in, err, msg)
		}
	}
}
