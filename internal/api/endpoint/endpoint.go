package endpoint

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/auth"
)

// methodOrder 是 Django View.http_method_names 的順序，Allow header 依此排列。
var methodOrder = []string{
	http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
	http.MethodDelete, http.MethodHead, http.MethodOptions,
}

// Endpoint 描述一個 API endpoint，對應 DRF 的一個 APIView。
type Endpoint struct {
	// Name 與 Description 出現在 OPTIONS 的 metadata，對應 DRF 的
	// get_view_name()／get_view_description()。
	Name        string
	Description string
	// Handlers 依 HTTP 方法提供 handler。有 GET 時也會處理 HEAD；
	// OPTIONS 由 Register 自動提供。不可包含 HEAD 或 OPTIONS。
	Handlers map[string]http.HandlerFunc
	// Actions 回傳 OPTIONS metadata 中的 actions：render.Actions（AWX）或
	// render.SimpleActions（DRF 的 SimpleMetadata）；回傳 nil 時不輸出。
	// 沒有可描述的欄位（例如 ping）時為 nil。
	Actions func(*http.Request) (any, error)
	// OnError 寫出 Actions 回傳的錯誤；有 Actions 時必須設定（logger 由呼叫端提供，ADR 0018）。
	OnError func(http.ResponseWriter, *http.Request, error)
	// Types、SearchFields、MaxPageSize 是 AWX 加在 metadata 的資訊：
	// 這個 endpoint 處理的物件 type、?search= 比對的欄位、列表的每頁筆數上限。
	Types        []string
	SearchFields []string
	MaxPageSize  int
	// Anonymous 為 true 時不需要驗證（例如 API 根路徑與 ping），對應 DRF 的 AllowAny。
	// 預設需要驗證。
	Anonymous bool
}

// Register 依 Endpoint 註冊 handler，行為與 DRF 的 APIView 相同：
//
//   - 每個回應都帶 Allow header。
//   - 先檢查驗證（見 [auth.FromContext]）：憑證錯誤或 CSRF 失敗時回 401／403，
//     即使是匿名的 endpoint；不是匿名的 endpoint 沒有憑證時回 401。
//     驗證先於方法的檢查，與 DRF 相同。
//   - 不是匿名的 endpoint 再檢查 token 的 scope（[auth.Identity.Allows]）：read 的 token 送出寫入請求
//     時回 403，同樣先於方法的檢查（ADR 0032）。
//   - OPTIONS 回 200 與 metadata（name、description、renders、parses、actions）。
//   - 其他方法回 405 與 {"detail": "Method \"X\" not allowed."}。
func Register(mux *http.ServeMux, pattern string, e Endpoint) {
	for _, m := range []string{http.MethodHead, http.MethodOptions} {
		if _, ok := e.Handlers[m]; ok {
			panic(fmt.Sprintf("endpoint %s: %s is provided by Register and must not be in handlers", pattern, m))
		}
	}
	if e.Actions != nil && e.OnError == nil {
		panic(fmt.Sprintf("endpoint %s: Actions without OnError", pattern))
	}
	if f := observer.Load(); f != nil {
		(*f)(pattern, slices.Sorted(maps.Keys(e.Handlers)))
	}
	allowed := allowedMethods(e.Handlers)
	allow := strings.Join(allowed, ", ")
	withAllow := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", allow)
			st := auth.FromContext(r.Context())
			switch {
			case st.Err != nil:
				writeAuthError(w, r, st.Err)
			case st.Identity == nil && !e.Anonymous:
				writeAuthError(w, r, auth.ErrNotAuthenticated)
			case st.Identity != nil && !e.Anonymous && !st.Identity.Allows(r.Method):
				render.Forbidden(w, "")
			default:
				h(w, r)
			}
		}
	}

	for method, h := range e.Handlers {
		mux.HandleFunc(method+" "+pattern, withAllow(h))
	}
	mux.HandleFunc(http.MethodOptions+" "+pattern, withAllow(func(w http.ResponseWriter, r *http.Request) {
		md := render.Metadata{
			Name:         e.Name,
			Description:  e.Description,
			Renders:      []string{render.MediaTypeJSON},
			Parses:       []string{render.MediaTypeJSON},
			Types:        e.Types,
			SearchFields: e.SearchFields,
			MaxPageSize:  e.MaxPageSize,
		}
		if e.Actions != nil {
			a, err := e.Actions(r)
			if err != nil {
				e.OnError(w, r, err)
				return
			}
			md.Actions = a
		}
		render.JSON(w, http.StatusOK, md)
	}))
	mux.HandleFunc(pattern, withAllow(func(w http.ResponseWriter, r *http.Request) {
		render.MethodNotAllowed(w, r)
	}))
}

// observer 是 Observe 設定的函式。
var observer atomic.Pointer[func(pattern string, methods []string)]

// Observe 讓 f 收到之後註冊的每個 endpoint 的 pattern 與方法（不含 HEAD、OPTIONS），直到呼叫 stop。
// 只給測試使用：http.ServeMux 不能列出已註冊的路徑，而稽核紀錄的測試要逐一檢查所有的寫入端點
// （ADR 0033）。
func Observe(f func(pattern string, methods []string)) (stop func()) {
	observer.Store(&f)
	return func() { observer.Store(nil) }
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
