package settings

import (
	"encoding/json"
	"reflect"
	"testing"
)

func newTestRegistry(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry()
	if err := r.RegisterCategory(Category{Slug: "jobs", Name: "Jobs"}); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterCategory(Category{Slug: "system", Name: "System"}); err != nil {
		t.Fatal(err)
	}
	r.MustRegister(
		Definition{Key: "AWX_TASK_ENV", Category: "jobs", Type: Object, Default: map[string]any{}},
		Definition{Key: "DEFAULT_JOB_TIMEOUT", Category: "jobs", Type: Int, Default: 0, Min: new(int64(0))},
		Definition{Key: "AD_HOC_COMMANDS", Category: "jobs", Type: StringList, Default: []string{"command", "shell"}},
		Definition{Key: "ACTIVITY_STREAM_ENABLED", Category: "system", Type: Bool, Default: true},
		Definition{Key: "LOG_AGGREGATOR_LEVEL", Category: "system", Type: String, Default: "INFO", Choices: []string{"DEBUG", "INFO", "WARNING", "ERROR"}},
		Definition{Key: "TOWER_URL_BASE", Category: "system", Type: String, Default: nil, AllowNull: true},
		Definition{Key: "SYSTEM_ID", Category: "system", Type: String, Default: "default-id", ReadOnly: true},
	)
	return r
}

func TestRegisterRejectsInvalidDefinitions(t *testing.T) {
	tests := map[string]Definition{
		"lowercase key":     {Key: "lower", Category: "jobs", Type: Bool, Default: false},
		"duplicate key":     {Key: "DEFAULT_JOB_TIMEOUT", Category: "jobs", Type: Int, Default: 0},
		"unknown category":  {Key: "X", Category: "nope", Type: Bool, Default: false},
		"invalid type":      {Key: "X", Category: "jobs", Default: false},
		"default mismatch":  {Key: "X", Category: "jobs", Type: Int, Default: "1"},
		"null default":      {Key: "X", Category: "jobs", Type: StringList},
		"default below min": {Key: "X", Category: "jobs", Type: Int, Default: -1, Min: new(int64(0))},
		"min on string":     {Key: "X", Category: "jobs", Type: String, Default: "", Min: new(int64(0))},
		"choices on int":    {Key: "X", Category: "jobs", Type: Int, Default: 0, Choices: []string{"a"}},
	}
	for name, d := range tests {
		t.Run(name, func(t *testing.T) {
			if err := newTestRegistry(t).Register(d); err == nil {
				t.Error("expected error")
			}
		})
	}
}

func TestRegistryOrderAndCategories(t *testing.T) {
	r := newTestRegistry(t)
	var keys []string
	for _, d := range r.Definitions("system") {
		keys = append(keys, d.Key)
	}
	want := []string{"ACTIVITY_STREAM_ENABLED", "LOG_AGGREGATOR_LEVEL", "TOWER_URL_BASE", "SYSTEM_ID"}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("keys = %v, want %v", keys, want)
	}
	if got := len(r.Definitions("")); got != 7 {
		t.Errorf("all definitions = %d, want 7", got)
	}
	if got := r.Categories(); len(got) != 2 || got[0].Slug != "jobs" {
		t.Errorf("categories = %v", got)
	}
	// 預設值會正規化成 decode 的型別。
	d, _ := r.Lookup("DEFAULT_JOB_TIMEOUT")
	if _, ok := d.Default.(int64); !ok {
		t.Errorf("default type = %T, want int64", d.Default)
	}
}

func TestDecode(t *testing.T) {
	r := newTestRegistry(t)
	tests := []struct {
		key  string
		raw  string
		want any
		ok   bool
	}{
		{"ACTIVITY_STREAM_ENABLED", `false`, false, true},
		{"ACTIVITY_STREAM_ENABLED", `"false"`, nil, false},
		{"ACTIVITY_STREAM_ENABLED", `null`, nil, false},
		{"DEFAULT_JOB_TIMEOUT", `3600`, int64(3600), true},
		{"DEFAULT_JOB_TIMEOUT", `-1`, nil, false},
		{"DEFAULT_JOB_TIMEOUT", `1.5`, nil, false},
		{"DEFAULT_JOB_TIMEOUT", `1 2`, nil, false},
		{"LOG_AGGREGATOR_LEVEL", `"DEBUG"`, "DEBUG", true},
		{"LOG_AGGREGATOR_LEVEL", `"TRACE"`, nil, false},
		{"TOWER_URL_BASE", `null`, nil, true},
		{"TOWER_URL_BASE", `"https://playcue.example.com"`, "https://playcue.example.com", true},
		{"AD_HOC_COMMANDS", `["ping"]`, []string{"ping"}, true},
		{"AD_HOC_COMMANDS", `[]`, []string{}, true},
		{"AD_HOC_COMMANDS", `[1]`, nil, false},
		{"AWX_TASK_ENV", `{"HTTPS_PROXY": "http://proxy:3128"}`, map[string]any{"HTTPS_PROXY": "http://proxy:3128"}, true},
		{"AWX_TASK_ENV", `[]`, nil, false},
		{"AWX_TASK_ENV", `{"RETRIES": 3, "NESTED": {"N": 1.5}}`, map[string]any{"RETRIES": float64(3), "NESTED": map[string]any{"N": 1.5}}, true},
		// 單一值之後還有多餘的內容
		{"DEFAULT_JOB_TIMEOUT", `3600]`, nil, false},
		{"LOG_AGGREGATOR_LEVEL", `"DEBUG"}`, nil, false},
		{"AWX_TASK_ENV", `{"A": "x"}}`, nil, false},
		{"ACTIVITY_STREAM_ENABLED", ``, nil, false},
		// PostgreSQL 的 jsonb 不接受 \u0000
		{"TOWER_URL_BASE", `"a\u0000b"`, nil, false},
		{"AD_HOC_COMMANDS", `["ok", "a\u0000b"]`, nil, false},
		{"AWX_TASK_ENV", `{"A": {"B": ["x\u0000"]}}`, nil, false},
		{"AWX_TASK_ENV", `{"A\u0000": "x"}`, nil, false},
	}
	for _, tt := range tests {
		d := r.byKey[tt.key]
		got, err := d.decode(json.RawMessage(tt.raw))
		if (err == nil) != tt.ok {
			t.Errorf("%s %s: err = %v, want ok=%v", tt.key, tt.raw, err, tt.ok)
			continue
		}
		if tt.ok && !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s %s = %#v, want %#v", tt.key, tt.raw, got, tt.want)
		}
	}
}

// Lookup 與 Definitions 回傳的內容被修改時，不影響註冊表。
func TestDefinitionsAreCopies(t *testing.T) {
	r := newTestRegistry(t)

	d, _ := r.Lookup("AD_HOC_COMMANDS")
	d.Default.([]string)[0] = "raw"
	ld, _ := r.Lookup("DEFAULT_JOB_TIMEOUT")
	*ld.Min = 100
	for _, d := range r.Definitions("system") {
		if len(d.Choices) > 0 {
			d.Choices[0] = "TRACE"
		}
	}

	if got, _ := r.Lookup("AD_HOC_COMMANDS"); got.Default.([]string)[0] != "command" {
		t.Errorf("default changed: %v", got.Default)
	}
	if got, _ := r.Lookup("DEFAULT_JOB_TIMEOUT"); *got.Min != 0 {
		t.Errorf("min changed: %d", *got.Min)
	}
	if got, _ := r.Lookup("LOG_AGGREGATOR_LEVEL"); got.Choices[0] != "DEBUG" {
		t.Errorf("choices changed: %v", got.Choices)
	}
}

// Register 不與呼叫端共用 Min 等指標。
func TestRegisterCopiesInput(t *testing.T) {
	r := newTestRegistry(t)
	limit := int64(10)
	choices := []string{"a", "b"}
	r.MustRegister(
		Definition{Key: "X", Category: "jobs", Type: Int, Default: 0, Max: &limit},
		Definition{Key: "Y", Category: "jobs", Type: String, Default: "a", Choices: choices},
	)
	limit = 0
	choices[0] = "z"
	if d, _ := r.Lookup("X"); *d.Max != 10 {
		t.Errorf("max = %d, want 10", *d.Max)
	}
	if d, _ := r.Lookup("Y"); d.Choices[0] != "a" {
		t.Errorf("choices = %v", d.Choices)
	}
}

func TestObjectDefaultNumbers(t *testing.T) {
	r := newTestRegistry(t)
	r.MustRegister(Definition{Key: "RETRY", Category: "jobs", Type: Object, Default: map[string]any{"retries": 3}})
	d, _ := r.Lookup("RETRY")
	if got := d.Default.(map[string]any)["retries"]; got != float64(3) {
		t.Errorf("retries = %#v, want float64(3)", got)
	}
}

func TestNewDefaultRegistry(t *testing.T) {
	r := NewDefaultRegistry()
	d, ok := r.Lookup("INSTALL_UUID")
	if !ok || !d.ReadOnly || d.Category != CategorySystem {
		t.Errorf("INSTALL_UUID = %+v, %v", d, ok)
	}
}

func TestStringListRejectsNull(t *testing.T) {
	d := Definition{Type: StringList}
	if _, err := d.decode(raw(`["a", null]`)); err == nil {
		t.Error("null item accepted")
	}
	if v, err := d.decode(raw(`["a", ""]`)); err != nil || !reflect.DeepEqual(v, []string{"a", ""}) {
		t.Errorf("decode = %v, %v", v, err)
	}
}
