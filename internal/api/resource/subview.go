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
	// Post 處理 POST，例如啟動或取消工作，成功時回 202；nil 時不提供。不讀取請求的內容。
	Post func(ctx context.Context, c *Context, parent P) (*Accepted, error)
	// Launch 處理 POST，同 Post，但讀取請求的內容，成功時回 201，例如以 job template 啟動 job。不能與 Post 同時設定。
	Launch func(ctx context.Context, c *Context, parent P, p *Payload) (*Accepted, error)
}

// Accepted 是 SubView.Post 與 Launch 的結果。
type Accepted struct {
	// Location 是新的工作的網址，空字串時沒有這個 header。
	Location string
	// Body 是回應的內容，nil 時沒有內容。
	Body any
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
	if v.Post != nil || v.Launch != nil {
		m[http.MethodPost] = handle(func(w http.ResponseWriter, r *http.Request, parent P) (any, error) {
			c, status := &Context{Request: r, Prefix: prefix}, http.StatusAccepted
			var out *Accepted
			var err error
			if v.Launch != nil {
				p := a.readPayload(w, r, false)
				if p == nil {
					return nil, nil
				}
				status = http.StatusCreated
				out, err = v.Launch(r.Context(), c, parent, p)
			} else {
				out, err = v.Post(r.Context(), c, parent)
			}
			if err != nil {
				return nil, err
			}
			if out.Location != "" {
				w.Header().Set("Location", out.Location)
			}
			if out.Body == nil {
				w.WriteHeader(status)
			} else {
				render.JSON(w, status, out.Body)
			}
			return nil, nil
		})
	}
	endpoint.Register(mux, prefix+v.Parent.Path+"/{key}/"+v.Path+"/{$}", endpoint.Endpoint{Name: v.Name, Handlers: m})
}
