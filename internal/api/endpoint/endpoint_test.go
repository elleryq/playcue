package endpoint

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
)

func noop(http.ResponseWriter, *http.Request) {}

// authenticated 讓請求以已驗證的使用者通過 endpoint 的驗證檢查。
func authenticated(h http.Handler) http.Handler {
	return withState(auth.State{Identity: &auth.Identity{User: identity.User{ID: 1, Username: "admin"}, Method: auth.MethodBasic}}, h)
}

func withState(st auth.State, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(auth.NewContext(r.Context(), st)))
	})
}

func TestAllowedMethods(t *testing.T) {
	tests := []struct {
		methods []string
		want    []string
	}{
		{[]string{http.MethodGet}, []string{"GET", "HEAD", "OPTIONS"}},
		{[]string{http.MethodPost, http.MethodGet}, []string{"GET", "POST", "HEAD", "OPTIONS"}},
		{[]string{http.MethodDelete, http.MethodPatch, http.MethodPut, http.MethodGet}, []string{"GET", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}},
		{[]string{http.MethodPost}, []string{"POST", "OPTIONS"}},
		{[]string{"PURGE", "LINK", http.MethodGet}, []string{"GET", "HEAD", "OPTIONS", "LINK", "PURGE"}},
	}
	for _, tt := range tests {
		handlers := map[string]http.HandlerFunc{}
		for _, m := range tt.methods {
			handlers[m] = noop
		}
		if got := allowedMethods(handlers); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("allowedMethods(%v) = %v, want %v", tt.methods, got, tt.want)
		}
	}
}

// endpoint 提供 actions 時，OPTIONS 的 metadata 包含各方法的欄位資訊，
// 並依方法做與 AWX determine_actions 相同的後處理。
func TestRegisterOptionsWithActions(t *testing.T) {
	id := render.FieldInfo{Type: "integer", Label: "ID", ReadOnly: true, Filterable: new(true)}
	name := render.FieldInfo{Type: "string", Label: "Name", Required: true, MaxLength: new(512), Filterable: new(true)}
	password := render.FieldInfo{Type: "string", Label: "Password", WriteOnly: true, HasDefault: true, Default: ""}
	kind := render.FieldInfo{Type: "choice", Label: "Kind", HasDefault: true, Default: nil, Choices: [][2]any{{"a", "A"}}}
	tags := render.FieldInfo{Type: "list", Choices: [][2]any{}}

	mux := http.NewServeMux()
	Register(mux, "/api/v2/widgets/{$}", Endpoint{
		Name:        "Widgets",
		Description: "List widgets.",
		Handlers:    map[string]http.HandlerFunc{http.MethodGet: noop, http.MethodPost: noop},
		Actions: func(*http.Request) (any, error) {
			fields := map[string]render.FieldInfo{"id": id, "name": name, "password": password, "kind": kind, "tags": tags}
			return render.Actions{"GET": fields, "POST": fields}, nil
		},
		OnError: func(http.ResponseWriter, *http.Request, error) {},
	})

	rec := httptest.NewRecorder()
	authenticated(mux).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/api/v2/widgets/", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Allow") != "GET, POST, HEAD, OPTIONS" {
		t.Fatalf("status = %d, Allow = %q", rec.Code, rec.Header().Get("Allow"))
	}
	var got struct {
		Actions map[string]map[string]json.RawMessage `json:"actions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]string{
		// GET：沒有 required、read_only、default、min/max_length；write_only 的欄位省略。
		"GET": {
			"id":   `{"type":"integer","hidden":false,"label":"ID","filterable":true}`,
			"name": `{"type":"string","hidden":false,"label":"Name","filterable":true}`,
			"kind": `{"type":"choice","hidden":false,"label":"Kind","choices":[["a","A"]]}`,
			"tags": `{"type":"list","hidden":false,"choices":[]}`,
		},
		// POST：read_only 的欄位省略；required、read_only 一定輸出；default 為 null 時也輸出。
		"POST": {
			"name":     `{"type":"string","required":true,"hidden":false,"read_only":false,"label":"Name","max_length":512,"filterable":true}`,
			"password": `{"type":"string","required":false,"hidden":false,"read_only":false,"label":"Password","default":"","write_only":true}`,
			"kind":     `{"type":"choice","required":false,"hidden":false,"read_only":false,"label":"Kind","default":null,"choices":[["a","A"]]}`,
			"tags":     `{"type":"list","required":false,"hidden":false,"read_only":false,"choices":[]}`,
		},
	}
	for method, fields := range want {
		if len(got.Actions[method]) != len(fields) {
			t.Errorf("%s fields = %v, want %d fields", method, got.Actions[method], len(fields))
		}
		for name, w := range fields {
			if g := string(got.Actions[method][name]); g != w {
				t.Errorf("%s %s =\n  %s\nwant\n  %s", method, name, g, w)
			}
		}
	}
}

// 成功的回應也帶 Allow（與 DRF 相同）。
func TestRegisterAllowOnSuccess(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, "/x/{$}", Endpoint{Handlers: map[string]http.HandlerFunc{http.MethodGet: noop}})
	rec := httptest.NewRecorder()
	authenticated(mux).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x/", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Allow") != "GET, HEAD, OPTIONS" {
		t.Errorf("status = %d, Allow = %q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestRegisterRejectsHeadAndOptionsHandlers(t *testing.T) {
	for _, m := range []string{http.MethodHead, http.MethodOptions} {
		t.Run(m, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("expected panic")
				}
			}()
			Register(http.NewServeMux(), "/x/{$}", Endpoint{Handlers: map[string]http.HandlerFunc{m: noop}})
		})
	}
}

// Actions 的錯誤要由呼叫端以自己的 logger 處理（ADR 0018），沒有 OnError 是程式錯誤。
func TestRegisterRequiresOnError(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("expected panic")
		}
	}()
	Register(http.NewServeMux(), "/x/{$}", Endpoint{
		Handlers: map[string]http.HandlerFunc{http.MethodGet: noop},
		Actions:  func(*http.Request) (any, error) { return nil, nil },
	})
}

func TestRegisterMethodNotAllowed(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, "/x/{$}", Endpoint{Handlers: map[string]http.HandlerFunc{http.MethodPost: noop}})
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodDelete, "TRACE"} {
		rec := httptest.NewRecorder()
		authenticated(mux).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, "/x/", nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST, OPTIONS" {
			t.Errorf("%s: status = %d, Allow = %q", method, rec.Code, rec.Header().Get("Allow"))
		}
	}
}
