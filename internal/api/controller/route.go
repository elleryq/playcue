package controller

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/elleryq/playcue/internal/api/render"
)

// methodOrder 是 Django View.http_method_names 的順序，Allow header 依此排列。
var methodOrder = []string{
	http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
	http.MethodDelete, http.MethodHead, http.MethodOptions,
}

// endpoint 描述一個 API endpoint，對應 DRF 的一個 APIView。
type endpoint struct {
	// name 與 description 出現在 OPTIONS 的 metadata，對應 DRF 的
	// get_view_name()／get_view_description()。
	name        string
	description string
	// handlers 依 HTTP 方法提供 handler。有 GET 時也會處理 HEAD；
	// OPTIONS 由 route 自動提供。不可包含 HEAD 或 OPTIONS。
	handlers map[string]http.HandlerFunc
	// actions 回傳 OPTIONS metadata 中的 actions（方法 → 欄位資訊）。
	// 沒有可描述的欄位（例如 ping）時為 nil。
	actions func(*http.Request) render.Actions
}

// route 依 endpoint 註冊 handler，行為與 DRF 的 APIView 相同：
//
//   - 每個回應都帶 Allow header。
//   - OPTIONS 回 200 與 metadata（name、description、renders、parses、actions）。
//   - 其他方法回 405 與 {"detail": "Method \"X\" not allowed."}。
func route(mux *http.ServeMux, pattern string, e endpoint) {
	for _, m := range []string{http.MethodHead, http.MethodOptions} {
		if _, ok := e.handlers[m]; ok {
			panic(fmt.Sprintf("route %s: %s is provided by route and must not be in handlers", pattern, m))
		}
	}
	allowed := allowedMethods(e.handlers)
	allow := strings.Join(allowed, ", ")
	withAllow := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", allow)
			h(w, r)
		}
	}

	for method, h := range e.handlers {
		mux.HandleFunc(method+" "+pattern, withAllow(h))
	}
	mux.HandleFunc(http.MethodOptions+" "+pattern, withAllow(func(w http.ResponseWriter, r *http.Request) {
		md := render.Metadata{
			Name:        e.name,
			Description: e.description,
			Renders:     []string{render.MediaTypeJSON},
			Parses:      []string{render.MediaTypeJSON},
		}
		if e.actions != nil {
			md.Actions = e.actions(r)
		}
		render.JSON(w, http.StatusOK, md)
	}))
	mux.HandleFunc(pattern, withAllow(func(w http.ResponseWriter, r *http.Request) {
		render.MethodNotAllowed(w, r)
	}))
}

// allowedMethods 回傳依 Django 順序排列的允許方法，包含 HEAD（有 GET 時）與 OPTIONS。
func allowedMethods(handlers map[string]http.HandlerFunc) []string {
	var allowed []string
	for _, m := range methodOrder {
		_, ok := handlers[m]
		switch {
		case ok,
			m == http.MethodHead && handlers[http.MethodGet] != nil,
			m == http.MethodOptions:
			allowed = append(allowed, m)
		}
	}
	// methodOrder 以外的方法（例如自訂方法）依字母順序排在最後。
	var others []string
	for m := range handlers {
		if !slices.Contains(methodOrder, m) {
			others = append(others, m)
		}
	}
	slices.Sort(others)
	return append(allowed, others...)
}
