package resource

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
)

func payload(t *testing.T, body string, partial bool) *Payload {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	return NewPayload(raw, partial)
}

func TestPayloadFields(t *testing.T) {
	p := payload(t, `{
		"name": "  ops  ", "blank": " ", "num": 12, "obj": {}, "long": "abcdef", "nul": null,
		"i1": "5", "i2": 5.0, "i3": 5.5, "i4": true, "i5": -1,
		"b1": "yes", "b2": 0, "b3": "maybe", "b4": 2,
		"r1": 3, "r2": "4", "r3": null, "r4": "x", "r5": true,
		"nulchar": "a\u0000b", "ns1": null, "ns2": "x"
	}`, false)

	check := func(got, want any, ok, wantOK bool, field string) {
		t.Helper()
		if got != want || ok != wantOK {
			t.Errorf("%s = %v, %v; want %v, %v", field, got, ok, want, wantOK)
		}
	}
	s, ok := p.String("name", StringField{Required: true, MaxLength: 10})
	check(s, "ops", ok, true, "name")
	s, ok = p.String("num", StringField{})
	check(s, "12", ok, true, "num")
	_, ok = p.String("blank", StringField{})
	check(nil, nil, ok, false, "blank")
	s, ok = p.String("blank", StringField{AllowBlank: true, KeepWhitespace: true})
	check(s, " ", ok, true, "blank (keep)")
	_, ok = p.String("obj", StringField{})
	check(nil, nil, ok, false, "obj")
	_, ok = p.String("long", StringField{MaxLength: 3})
	check(nil, nil, ok, false, "long")
	_, ok = p.String("nul", StringField{})
	check(nil, nil, ok, false, "nul")
	_, ok = p.String("missing", StringField{Required: true})
	check(nil, nil, ok, false, "missing")
	_, ok = p.String("optional", StringField{})
	check(nil, nil, ok, false, "optional")

	n, ok := p.Int("i1", IntField{})
	check(n, int64(5), ok, true, "i1")
	n, ok = p.Int("i2", IntField{})
	check(n, int64(5), ok, true, "i2")
	_, ok = p.Int("i3", IntField{})
	check(nil, nil, ok, false, "i3")
	_, ok = p.Int("i4", IntField{})
	check(nil, nil, ok, false, "i4")
	_, ok = p.Int("i5", IntField{Min: new(int64(0))})
	check(nil, nil, ok, false, "i5")

	b, ok := p.Bool("b1", BoolField{})
	check(b, true, ok, true, "b1")
	b, ok = p.Bool("b2", BoolField{})
	check(b, false, ok, true, "b2")
	_, ok = p.Bool("b3", BoolField{})
	check(nil, nil, ok, false, "b3")
	_, ok = p.Bool("b4", BoolField{})
	check(nil, nil, ok, false, "b4")

	_, ok = p.String("nulchar", StringField{})
	check(nil, nil, ok, false, "nulchar")
	ns, ok := p.NullableString("ns1", StringField{})
	check(ns == nil, true, ok, true, "ns1")
	ns, ok = p.NullableString("ns2", StringField{})
	check(*ns, "x", ok, true, "ns2")

	r, ok := p.Ref("r1", RefField{})
	check(*r, int64(3), ok, true, "r1")
	r, ok = p.Ref("r2", RefField{})
	check(*r, int64(4), ok, true, "r2")
	r, ok = p.Ref("r3", RefField{AllowNull: true})
	check(r == nil, true, ok, true, "r3")
	_, ok = p.Ref("r4", RefField{})
	check(nil, nil, ok, false, "r4")
	_, ok = p.Ref("r5", RefField{})
	check(nil, nil, ok, false, "r5")
	p.RefNotFound("r1", 3)

	var ve *ValidationError
	if err := p.Err(); err == nil || !asValidation(err, &ve) {
		t.Fatalf("Err = %v", err)
	}
	want := map[string][]string{
		"blank":   {"This field may not be blank."},
		"obj":     {"Not a valid string."},
		"long":    {"Ensure this field has no more than 3 characters."},
		"nul":     {"This field may not be null."},
		"missing": {"This field is required."},
		"i3":      {"A valid integer is required."},
		"i4":      {"A valid integer is required."},
		"i5":      {"Ensure this value is greater than or equal to 0."},
		"b3":      {"Must be a valid boolean."},
		"b4":      {"Must be a valid boolean."},
		"r4":      {"Incorrect type. Expected pk value, received str."},
		"r5":      {"Incorrect type. Expected pk value, received bool."},
		"r1":      {`Invalid pk "3" - object does not exist.`},
		"nulchar": {"Null characters are not allowed."},
	}
	if !reflect.DeepEqual(ve.Fields, want) {
		t.Errorf("errors =\n%v\nwant\n%v", ve.Fields, want)
	}
}

func asValidation(err error, ve **ValidationError) bool { return errors.As(err, ve) }

// PATCH 不檢查必填欄位。
func TestPayloadPartial(t *testing.T) {
	p := payload(t, `{}`, true)
	if _, ok := p.String("name", StringField{Required: true}); ok {
		t.Error("ok for missing field")
	}
	if err := p.Err(); err != nil {
		t.Errorf("Err = %v", err)
	}
}

func TestReadPayload(t *testing.T) {
	a := ControllerAPI(nil)
	tests := []struct {
		name, contentType, body string
		status                  int
		resp                    string
	}{
		{"empty body", "", "", 0, ""},
		{"object", "application/json; charset=utf-8", `{"a": 1}`, 0, ""},
		{"wrong type", "text/plain", `{}`, 415, `{"detail":"Unsupported media type \"text/plain\" in request."}`},
		{"no type", "", `{}`, 415, `{"detail":"Unsupported media type \"\" in request."}`},
		{"list", "application/json", `[1]`, 400, `{"__all__":["Invalid data. Expected a dictionary, but got list."]}`},
		{"null", "application/json", `null`, 400, `{"__all__":["Invalid data. Expected a dictionary, but got NoneType."]}`},
		{"trailing", "application/json", `{} {}`, 400, `{"detail":"JSON parse error - extra data after JSON value"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(tt.body))
			if tt.contentType != "" {
				r.Header.Set("Content-Type", tt.contentType)
			}
			w := httptest.NewRecorder()
			p := a.readPayload(w, r, false)
			if tt.status == 0 {
				if p == nil {
					t.Fatalf("payload = nil, response %d %s", w.Code, w.Body)
				}
				return
			}
			if p != nil || w.Code != tt.status || w.Body.String() != tt.resp {
				t.Errorf("payload = %v, response %d %s; want %d %s", p, w.Code, w.Body, tt.status, tt.resp)
			}
		})
	}

	// JSON 語法錯誤
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`{"a":`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	if a.readPayload(w, r, false) != nil || w.Code != 400 || !strings.Contains(w.Body.String(), "JSON parse error - ") {
		t.Errorf("response %d %s", w.Code, w.Body)
	}
}

func TestPaging(t *testing.T) {
	a := ControllerAPI(nil)
	sizes := map[string]int{"": 25, "page_size=10": 10, "page_size=500": 200, "page_size=0": 25, "page_size=x": 25}
	for qs, want := range sizes {
		v, _ := url.ParseQuery(qs)
		if got := a.pageSize(v); got != want {
			t.Errorf("pageSize(%q) = %d, want %d", qs, got, want)
		}
	}

	pages := []struct {
		qs    string
		count int64
		want  int
		ok    bool
	}{
		{"", 0, 1, true}, // 沒有資料時第 1 頁仍然合法
		{"page=2", 0, 0, false},
		{"page=3", 60, 3, true},
		{"page=4", 60, 0, false},
		{"page=last", 60, 3, true},
		{"page=0", 60, 0, false},
		{"page=x", 60, 0, false},
		{"page=1", -1, 1, true}, // count_disabled
		{"page=2", -1, 0, false},
	}
	for _, tt := range pages {
		v, _ := url.ParseQuery(tt.qs)
		got, err := pageNumber(v, tt.count, 25)
		if got != tt.want || (err == nil) != tt.ok {
			t.Errorf("pageNumber(%q, %d) = %d, %v", tt.qs, tt.count, got, err)
		}
	}

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v2/teams/?page=2&page_size=500&name__icontains=a%20b", nil)
	next, prev := a.pageLinks(r, 2, true)
	if *next != "/api/v2/teams/?name__icontains=a+b&page=3&page_size=200" || *prev != "/api/v2/teams/?name__icontains=a+b&page=1&page_size=200" {
		t.Errorf("links = %s, %s", *next, *prev)
	}
	g := GatewayAPI(nil)
	r = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/gateway/v1/teams/?page=2", nil)
	next, prev = g.pageLinks(r, 2, false)
	if next != nil || *prev != "/api/gateway/v1/teams/" {
		t.Errorf("gateway links = %v, %s", next, *prev)
	}
}

func TestNamedURL(t *testing.T) {
	if got := NamedURL([]string{"a+b/c"}, []string{"Default"}); got != "a[+]b%2Fc++Default" {
		t.Errorf("NamedURL = %q", got)
	}
	if got := NamedURL([]string{"ops"}, nil); got != "ops++" {
		t.Errorf("NamedURL = %q", got)
	}

	s := &query.Schema{Model: "Team", Table: "teams {t}", Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}.name", Type: query.String},
		{Name: "org", Column: "{t}.org", Type: query.String},
	}}
	format := [][]string{{"name"}, {"org"}}
	tests := []struct {
		key  string
		args []any
		ok   bool
	}{
		{"ops++Default", []any{"ops", "Default"}, true},
		{"a[+]b++100%", []any{"a+b", "100%"}, true},
		{"ops++", []any{"ops"}, true},
		{"ops", nil, false},
		{"++Default", nil, false},
		{"a+b++c", nil, false},
		{"a++b++c", nil, false},
	}
	// 值依欄位型別轉換；整數欄位不是數字時視為不存在。
	if _, ok := namedURLConds(s, [][]string{{"id"}}, "abc"); ok {
		t.Error("named URL with non-integer id: ok")
	}
	if _, ok := namedURLConds(s, [][]string{{"name"}}, "a%00"); ok {
		t.Error("named URL with NUL: ok")
	}
	for _, tt := range tests {
		conds, ok := namedURLConds(s, format, tt.key)
		if ok != tt.ok {
			t.Errorf("%q: ok = %v", tt.key, ok)
			continue
		}
		if !ok {
			continue
		}
		q := query.New(s)
		q.And(query.And(conds...))
		if _, args := q.Count(); !reflect.DeepEqual(args, tt.args) {
			t.Errorf("%q: args = %v, want %v", tt.key, args, tt.args)
		}
	}
}

func TestAttachID(t *testing.T) {
	tests := []struct {
		body  string
		id    int64
		has   bool
		isErr bool
	}{
		{`{}`, 0, false, false},
		{`{"id": 3}`, 3, true, false},
		{`{"id": 0}`, 0, false, false},
		{`{"id": null}`, 0, false, false},
		{`{"id": "3"}`, 0, true, true},
		{`{"id": 3.5}`, 0, true, true},
		{`{"id": true}`, 1, true, false},
	}
	for _, tt := range tests {
		id, has, err := attachID(payload(t, tt.body, false))
		if id != tt.id || has != tt.has || (err != nil) != tt.isErr {
			t.Errorf("%s: id=%d has=%v err=%v", tt.body, id, has, err)
		}
	}
}

// core 的錯誤與本套件的錯誤相同處理。
func TestWriteCoreErrors(t *testing.T) {
	a := ControllerAPI(slog.New(slog.DiscardHandler))
	ve := &core.ValidationError{}
	ve.AddField("name", "Organization with this Name already exists.")
	ve.AddNonField("Team with this Organization and Name already exists.")
	tests := []struct {
		err      error
		status   int
		wantBody string
	}{
		{fmt.Errorf("create: %w", ve), http.StatusBadRequest,
			`{"__all__":["Team with this Organization and Name already exists."],"name":["Organization with this Name already exists."]}`},
		{fmt.Errorf("get: %w", core.ErrNotFound), http.StatusNotFound, `{"detail":"Not found."}`},
	}
	for _, tt := range tests {
		w := httptest.NewRecorder()
		a.writeError(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v2/x/1/", nil), tt.err)
		if w.Code != tt.status || strings.TrimSpace(w.Body.String()) != tt.wantBody {
			t.Errorf("writeError(%v) = %d %s, want %d %s", tt.err, w.Code, w.Body, tt.status, tt.wantBody)
		}
	}
}

// 操作期間 actor 被刪除（core.ErrUnknownActor，包含資料庫外鍵違反包裝的錯誤）：視為驗證失效回 401，
// WWW-Authenticate 依 API 的 challenge，detail 依驗證方式與下一個請求相同。
func TestWriteUnknownActor(t *testing.T) {
	a := GatewayAPI(slog.New(slog.DiscardHandler))
	err := fmt.Errorf("%w (users_created_by_id_fkey)", core.ErrUnknownActor)
	gateway := endpoint.Challenge{Header: "Session"}
	tests := []struct {
		name      string
		session   bool
		challenge *endpoint.Challenge
		header    string
		detail    string
	}{
		{"basic", false, &gateway, "Session", "Invalid username/password."},
		{"session", true, &gateway, "Session", "Authentication credentials were not provided."},
		{"default challenge", false, nil, endpoint.DefaultChallenge.Header, "Invalid username/password."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := &auth.Identity{Method: auth.MethodBasic}
			if tt.session {
				id = &auth.Identity{Method: auth.MethodSession, Session: &auth.Session{}}
			}
			ctx := auth.NewContext(t.Context(), auth.State{Identity: id})
			if tt.challenge != nil {
				ctx = endpoint.WithChallenge(ctx, *tt.challenge)
			}
			w := httptest.NewRecorder()
			a.writeError(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/gateway/v1/teams/", nil), err)
			var body struct{ Detail string }
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != tt.header || body.Detail != tt.detail {
				t.Errorf("= %d %q %s, want 401 %q %q", w.Code, w.Header().Get("WWW-Authenticate"), w.Body, tt.header, tt.detail)
			}
		})
	}
}

// Error() 的欄位依名稱排序，有多個欄位錯誤時順序固定（#32）。
func TestValidationErrorOrder(t *testing.T) {
	const want = "validation failed: a: x; b: y; m: z1; m: z2; z: w; general"
	for range 20 {
		e := &ValidationError{Fields: map[string][]string{"z": {"w"}, "m": {"z1", "z2"}, "a": {"x"}, "b": {"y"}}, NonField: []string{"general"}}
		if got := e.Error(); got != want {
			t.Fatalf("Error() = %q, want %q", got, want)
		}
	}
	if got := NonFieldError("n").Error(); got != "validation failed: n" {
		t.Errorf("NonFieldError = %q", got)
	}
}
