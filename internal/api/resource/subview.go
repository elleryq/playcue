package resource

import (
	"context"
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
)

// SubView 是物件之下只有一個值（或由 Serve 輸出）的子端點：<Parent.Path>/<key>/<Path>/，例如 inventories/1/variable_data/。
type SubView[P any] struct {
	Name   string
	Parent *Resource[P]
	Path   string
	// Get 回傳要輸出的值。
	Get func(r *http.Request, parent P) (any, error)
	// Serve 自行寫出 GET 的回應，給不是 JSON 的內容使用，不能與 Get 同時設定。回傳錯誤時還沒有寫出任何內容。
	Serve func(w http.ResponseWriter, r *http.Request, parent P) error
	// Update 處理 PUT 與 PATCH，回傳修改後的值；nil 時不提供。
	Update func(ctx context.Context, parent P, p *Payload) (any, error)
}

// RegisterSubView 把子端點掛到 mux 的 prefix 之下。父物件不存在或看不到時回 404。
func RegisterSubView[P any](mux *http.ServeMux, a *API, prefix string, v *SubView[P]) {
	handle := func(fn func(w http.ResponseWriter, r *http.Request, parent P) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			parent, err := v.Parent.lookup(r.Context(), r.PathValue("key"))
			if err != nil {
				a.writeError(w, r, err)
				return
			}
			out, err := fn(w, r, parent)
			switch {
			case err != nil:
				a.writeError(w, r, err)
			case out != nil: // nil 時已經寫出回應
				render.JSON(w, http.StatusOK, out)
			}
		}
	}
	m := map[string]http.HandlerFunc{
		http.MethodGet: handle(func(w http.ResponseWriter, r *http.Request, parent P) (any, error) {
			if v.Serve != nil {
				return nil, v.Serve(w, r, parent)
			}
			return v.Get(r, parent)
		}),
	}
	if v.Update != nil {
		update := handle(func(w http.ResponseWriter, r *http.Request, parent P) (any, error) {
			p := a.readPayload(w, r, r.Method == http.MethodPatch)
			if p == nil {
				return nil, nil
			}
			return v.Update(r.Context(), parent, p)
		})
		m[http.MethodPut], m[http.MethodPatch] = update, update
	}
	endpoint.Register(mux, prefix+v.Parent.Path+"/{key}/"+v.Path+"/{$}", endpoint.Endpoint{Name: v.Name, Handlers: m})
}
