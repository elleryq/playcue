package resource

import (
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/query"
)

// ListView 是不屬於 Resource 或 SubList 的唯讀列表：列出的資源與範圍由路徑決定，例如
// role_user_access/<類型>/<id>/。
type ListView[T any] struct {
	Name string
	// Schema 是列出的資源的欄位，給 OPTIONS 使用。
	Schema *query.Schema
	// Resource 依請求的路徑回傳要列出的資源，範圍以它的 Visible 限制。回傳錯誤時所有方法（包括
	// OPTIONS）都以這個錯誤回應，例如 ErrNotFound。
	Resource func(r *http.Request) (*Resource[T], error)
}

// RegisterListView 把列表掛到 mux 的 prefix+pattern。篩選、排序、分頁與 Register 的列表相同。
func RegisterListView[T any](mux *http.ServeMux, a *API, prefix, pattern string, v *ListView[T]) {
	list := func(w http.ResponseWriter, r *http.Request) {
		res, err := v.Resource(r)
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		q, err := res.parse(r)
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		a.writePage(w, r, &Context{Request: r, Prefix: prefix}, res, q)
	}
	e := endpoint.Endpoint{
		Name:     v.Name,
		Handlers: map[string]http.HandlerFunc{http.MethodGet: list},
		Actions: func(r *http.Request) (any, error) {
			res, err := v.Resource(r)
			if err != nil {
				return nil, err
			}
			if actions := res.actions(a, res.Fields, http.MethodGet, http.MethodPost, false, nil); actions != nil {
				return actions(r)
			}
			return nil, nil
		},
		OnError: a.writeError,
	}
	if !a.SimpleMetadata {
		e.Types, e.SearchFields, e.MaxPageSize = []string{v.Schema.Type}, v.Schema.Search, a.MaxPageSize
	}
	endpoint.Register(mux, prefix+pattern, e)
}
