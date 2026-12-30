package resource

import (
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
)

// View 是不對應資料表中一筆資料的端點，例如 settings/<分類>/。各函式回傳的錯誤與資源的相同。
type View struct {
	Name string
	// Get 回傳要輸出的值。
	Get func(r *http.Request) (any, error)
	// Update 處理 PUT 與 PATCH，回傳修改後的值；nil 時不提供。
	Update func(r *http.Request, p *Payload) (any, error)
	// Delete 處理 DELETE，成功時回 204；nil 時不提供。
	Delete func(r *http.Request) error
	// Fields 回傳 OPTIONS 的欄位，以及使用者能不能修改；沒有權限時回傳錯誤。
	Fields func(r *http.Request) (fields []render.Field, writable bool, err error)
}

// RegisterView 把端點掛到 mux 的 prefix+pattern。
func RegisterView(mux *http.ServeMux, a *API, prefix, pattern string, v *View) {
	write := func(w http.ResponseWriter, r *http.Request, out any, err error) {
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		render.JSON(w, http.StatusOK, out)
	}
	e := endpoint.Endpoint{
		Name: v.Name,
		Handlers: map[string]http.HandlerFunc{http.MethodGet: func(w http.ResponseWriter, r *http.Request) {
			out, err := v.Get(r)
			write(w, r, out, err)
		}},
		OnError: a.writeError,
		Actions: func(r *http.Request) (any, error) {
			fields, writable, err := v.Fields(r)
			if err != nil {
				return nil, err
			}
			writable = writable && v.Update != nil
			if a.SimpleMetadata {
				if !writable {
					return nil, nil
				}
				return render.SimpleActions{http.MethodPut: fields}, nil
			}
			actions := render.Actions{http.MethodGet: render.FieldMap(fields)}
			if writable {
				actions[http.MethodPut] = render.FieldMap(fields)
			}
			return actions, nil
		},
	}
	if v.Update != nil {
		update := func(w http.ResponseWriter, r *http.Request) {
			if p := a.readPayload(w, r, r.Method == http.MethodPatch); p != nil {
				out, err := v.Update(r, p)
				write(w, r, out, err)
			}
		}
		e.Handlers[http.MethodPut], e.Handlers[http.MethodPatch] = update, update
	}
	if v.Delete != nil {
		e.Handlers[http.MethodDelete] = func(w http.ResponseWriter, r *http.Request) {
			if err := v.Delete(r); err != nil {
				a.writeError(w, r, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
	endpoint.Register(mux, prefix+pattern, e)
}

// ItemList 是項目由程式決定、不在資料表中的唯讀列表，例如 settings/。只有分頁的參數有作用。
type ItemList struct {
	Name   string
	Fields []render.Field
	Items  func(r *http.Request) ([]any, error)
}

// RegisterItemList 把列表掛到 mux 的 prefix+pattern。
func RegisterItemList(mux *http.ServeMux, a *API, prefix, pattern string, l *ItemList) {
	e := endpoint.Endpoint{
		Name: l.Name,
		Handlers: map[string]http.HandlerFunc{http.MethodGet: func(w http.ResponseWriter, r *http.Request) {
			items, err := l.Items(r)
			if err != nil {
				a.writeError(w, r, err)
				return
			}
			v := r.URL.Query()
			size := a.pageSize(v)
			page, err := pageNumber(v, int64(len(items)), size)
			if err != nil {
				render.JSON(w, http.StatusNotFound, render.Detail{Detail: err.Error()})
				return
			}
			start, end := min((page-1)*size, len(items)), min(page*size, len(items))
			next, previous := a.pageLinks(r, page, end < len(items))
			render.JSON(w, http.StatusOK, pageResponse{
				Count: int64(len(items)), Next: next, Previous: previous, Results: append([]any{}, items[start:end]...),
			})
		}},
	}
	if !a.SimpleMetadata {
		e.MaxPageSize = a.MaxPageSize
		e.Actions = func(*http.Request) (any, error) {
			return render.Actions{http.MethodGet: render.FieldMap(l.Fields)}, nil
		}
		e.OnError = a.writeError
	}
	endpoint.Register(mux, prefix+pattern, e)
}
