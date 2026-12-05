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
		Definition{Key: "INSTALL_UUID", Category: "system", Type: String, Default: "00000000-0000-0000-0000-000000000000", ReadOnly: true},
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
	want := []string{"ACTIVITY_STREAM_ENABLED", "LOG_AGGREGATOR_LEVEL", "TOWER_URL_BASE", "INSTALL_UUID"}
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
