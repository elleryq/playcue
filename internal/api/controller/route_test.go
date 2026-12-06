package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/elleryq/playcue/internal/api/render"
)

func noop(http.ResponseWriter, *http.Request) {}

func TestAllowedMethods(t *testing.T) {
	tests := []struct {
		methods []string
		want    []string
	}{
		{[]string{http.MethodGet}, []string{"GET", "HEAD", "OPTIONS"}},
		{[]string{http.MethodPost, http.MethodGet}, []string{"GET", "POST", "HEAD", "OPTIONS"}},
		{[]string{http.MethodDelete, http.MethodPatch, http.MethodPut, http.MethodGet}, []string{"GET", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}},
		{[]string{http.MethodPost}, []string{"POST", "OPTIONS"}},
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

// endpoint 提供 actions 時，OPTIONS 的 metadata 包含各方法的欄位資訊。
func TestRouteOptionsWithActions(t *testing.T) {
	mux := http.NewServeMux()
	route(mux, "/api/v2/widgets/{$}", endpoint{
		name:        "Widgets",
		description: "List widgets.",
		handlers:    map[string]http.HandlerFunc{http.MethodGet: noop, http.MethodPost: noop},
		actions: func(*http.Request) render.Actions {
			return render.Actions{
				"POST": {"name": {Type: "string", Required: true, Label: "Name", MaxLength: new(512)}},
				"GET":  {"id": {Type: "integer", Filterable: new(true)}},
			}
		},
	})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/api/v2/widgets/", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Allow") != "GET, POST, HEAD, OPTIONS" {
		t.Fatalf("status = %d, Allow = %q", rec.Code, rec.Header().Get("Allow"))
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"name":        "Widgets",
		"description": "List widgets.",
		"renders":     []any{"application/json"},
		"parses":      []any{"application/json"},
		"actions": map[string]any{
			"GET":  map[string]any{"id": map[string]any{"type": "integer", "required": false, "hidden": false, "filterable": true}},
			"POST": map[string]any{"name": map[string]any{"type": "string", "required": true, "hidden": false, "label": "Name", "max_length": float64(512)}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("metadata = %v\nwant %v", got, want)
	}
}

func TestRouteMethodNotAllowed(t *testing.T) {
	mux := http.NewServeMux()
	route(mux, "/x/{$}", endpoint{handlers: map[string]http.HandlerFunc{http.MethodPost: noop}})
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodDelete, "TRACE"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, "/x/", nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST, OPTIONS" {
			t.Errorf("%s: status = %d, Allow = %q", method, rec.Code, rec.Header().Get("Allow"))
		}
	}
}
