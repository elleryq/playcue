package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/query"
)

// SubList 描述關聯子端點：<Parent.Path>/<key>/<Path>/，例如 organizations/1/users/。
// 對應 AWX 的 SubListAPIView 與 SubListCreateAttachDetachAPIView。
type SubList[P, T any] struct {
	Name        string
	Description string
	Parent      *Resource[P]
	// Child 提供子物件的查詢、篩選欄位與表示。
	Child *Resource[T]
	// Path 是父物件之下的名稱，例如 "users"。
	Path string
	// Filter 回傳屬於父物件的子物件的條件，例如
	// teamSchema.Eq("organization", orgID)。
	Filter func(parent P) query.Cond

	// Associate 與 Disassociate 處理 POST {"id": N} 與
	// POST {"id": N, "disassociate": true}；必須是冪等的。都是 nil 時不提供。
	Associate    func(ctx context.Context, parent P, child T) error
	Disassociate func(ctx context.Context, parent P, child T) error
	// DisassociateID 取代 Disassociate，給不需要看得到子物件就能移除的關聯使用。沒有關聯時必須與移除成功相同，才不會透露
	// 子物件是否存在。
	DisassociateID func(ctx context.Context, parent P, id int64) error
	// Create 處理沒有 id 的 POST：在父物件之下建立子物件（例如在組織下建立 team），
	// 並建立關聯。nil 表示 POST 必須帶 id。
	Create func(ctx context.Context, parent P, p *Payload) (T, error)
	// CanCreate 決定 OPTIONS 是否列出 POST 的 actions：使用者能不能在 parent 之下建立子物件。
	// nil 時使用 Child.CanCreate。實際的權限檢查在 Create 中。
	CanCreate func(ctx context.Context, parent P) (bool, error)
	// Fields 是 OPTIONS 的 actions 所列的欄位，給與子資源的 serializer 不同時使用；nil 時使用 Child.Fields。
	Fields []render.Field
	// Limit 表示支援 ?limit=N：只回傳前 N 筆（最多 MaxPageSize），沒有分頁的欄位，也不計算總數，同 AWX 的事件列表。
	Limit bool
	// Association 不是 nil 時提供 associate/ 與 disassociate/（django-ansible-base 的格式）。
	Association *Association[P, T]
}

// RegisterSubList 把關聯子端點掛到 mux 的 prefix 之下。
//
// GET 列出屬於父物件的子物件，篩選、排序、分頁與列表相同。POST 的行為與
// AWX 的 SubListCreateAttachDetachAPIView 相同：
//
//   - {"id": N}：associate，成功時 204；子物件不存在時 400。
//   - {"id": N, "disassociate": true}：disassociate，成功時 204。
//   - 沒有 id：Create 不是 nil 時建立子物件並回 201，否則 400。
//
// 父物件不存在或看不到時，所有方法（包括 OPTIONS）都回 404。
func RegisterSubList[P, T any](mux *http.ServeMux, a *API, prefix string, s *SubList[P, T]) {
	h := &subHandlers[P, T]{api: a, prefix: prefix, s: s}
	m := map[string]http.HandlerFunc{http.MethodGet: h.list}
	if s.Associate != nil || s.Disassociate != nil || s.DisassociateID != nil || s.Create != nil {
		m[http.MethodPost] = h.post
	}
	e := endpoint.Endpoint{
		Name:         s.Name,
		Description:  s.Description,
		Handlers:     m,
		Actions:      s.actions(a),
		OnError:      a.writeError,
		Types:        []string{s.Child.Schema.Type},
		SearchFields: s.Child.Schema.Search,
		MaxPageSize:  a.MaxPageSize,
	}
	if a.SimpleMetadata {
		e.Types, e.SearchFields, e.MaxPageSize = nil, nil, 0
	}
	endpoint.Register(mux, prefix+s.Parent.Path+"/{key}/"+s.Path+"/{$}", e)
	if s.Association != nil {
		registerAssociation(mux, a, prefix, s)
	}
}

// actions 回傳 OPTIONS 的 actions。與 AWX 的 check_options_permissions 相同先找出父物件，
// 找不到時回傳 ErrNotFound（404）；POST 依使用者對這個父物件的權限列出。
func (s *SubList[P, T]) actions(a *API) func(*http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		parent, err := s.Parent.lookup(r.Context(), r.PathValue("key"))
		if err != nil {
			return nil, err
		}
		allowed := s.Child.canCreate
		if s.CanCreate != nil {
			allowed = func(r *http.Request) (bool, error) { return s.CanCreate(r.Context(), parent) }
		}
		child := s.Child.actions(a, orFields(s.Fields, s.Child.Fields), http.MethodGet, http.MethodPost, s.Create != nil, allowed)
		if child == nil {
			return nil, nil
		}
		return child(r)
	}
}

type subHandlers[P, T any] struct {
	api    *API
	prefix string
	s      *SubList[P, T]
}

func (h *subHandlers[P, T]) parent(w http.ResponseWriter, r *http.Request) (P, bool) {
	p, err := h.s.Parent.lookup(r.Context(), r.PathValue("key"))
	if err != nil {
		h.api.writeError(w, r, err)
		return p, false
	}
	return p, true
}

func (h *subHandlers[P, T]) list(w http.ResponseWriter, r *http.Request) {
	parent, ok := h.parent(w, r)
	if !ok {
		return
	}
	q, err := h.s.Child.parse(r)
	if err != nil {
		h.api.writeError(w, r, err)
		return
	}
	q.And(h.s.Filter(parent))
	c := &Context{Request: r, Prefix: h.prefix}
	if v := r.URL.Query(); h.s.Limit && v.Has("limit") {
		h.api.writeLimited(w, r, c, h.s.Child, q, query.Last(v, "limit"))
		return
	}
	h.api.writePage(w, r, c, h.s.Child, q)
}

func (h *subHandlers[P, T]) post(w http.ResponseWriter, r *http.Request) {
	parent, ok := h.parent(w, r)
	if !ok {
		return
	}
	p := h.api.readPayload(w, r, false)
	if p == nil {
		return
	}
	model := h.s.Child.Schema.Model

	id, hasID, err := attachID(p)
	if p.Has("disassociate") {
		switch {
		case h.s.Disassociate == nil && h.s.DisassociateID == nil:
			render.MethodNotAllowed(w, r)
		case !hasID:
			render.JSON(w, http.StatusBadRequest, render.Msg{Msg: `"id" is required to disassociate`})
		case err != nil:
			render.JSON(w, http.StatusBadRequest, render.Msg{Msg: err.Error()})
		case h.s.DisassociateID != nil:
			if err := h.s.DisassociateID(r.Context(), parent, id); err != nil {
				h.api.writeError(w, r, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			h.attach(w, r, parent, id, h.s.Disassociate)
		}
		return
	}
	switch {
	case err != nil:
		render.JSON(w, http.StatusBadRequest, render.Msg{Msg: err.Error()})
	case hasID && h.s.Associate != nil:
		h.attach(w, r, parent, id, h.s.Associate)
	case !hasID && h.s.Create != nil:
		h.create(w, r, parent, p)
	case !hasID:
		render.JSON(w, http.StatusBadRequest, render.Msg{Msg: fmt.Sprintf("%s 'id' field is missing.", model)})
	default:
		render.MethodNotAllowed(w, r)
	}
}

// errIDNotInteger 的訊息直接回傳給客戶端（{"msg": ...}），與 AWX 相同。
var errIDNotInteger = errors.New(`"id" field must be an integer.`) //nolint:staticcheck // ST1005：訊息與 AWX 的回應相同

// attachID 取出 associate／disassociate 的 id。與 AWX 相同，0、null 與不存在都視為沒有 id；
// 不是整數時回傳錯誤。
func attachID(p *Payload) (int64, bool, error) {
	raw, ok := p.Raw("id")
	if !ok {
		return 0, false, nil
	}
	switch v := decode(raw).(type) {
	case nil:
		return 0, false, nil
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, n != 0, nil
		}
	case bool:
		// Python 的 bool 是 int 的子類別：false 視為沒有 id，true 是 id 1。
		if !v {
			return 0, false, nil
		}
		return 1, true, nil
	case string:
		if v == "" {
			return 0, false, nil
		}
	}
	return 0, true, errIDNotInteger
}

// attach 找出子物件並呼叫 fn。子物件不存在或看不到時，與 AWX 的 get_object_or_400
// 相同回 400；看不到的物件也回 400，不透露它是否存在。
func (h *subHandlers[P, T]) attach(w http.ResponseWriter, r *http.Request, parent P, id int64, fn func(context.Context, P, T) error) {
	child, err := h.s.Child.byID(r.Context(), id)
	if errorsIsNotFound(err) {
		// AWX 的 get_object_or_400。
		render.BadRequest(w, h.s.Child.Schema.Model+" matching query does not exist.")
		return
	}
	if err != nil {
		h.api.writeError(w, r, err)
		return
	}
	if err := fn(r.Context(), parent, child); err != nil {
		h.api.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *subHandlers[P, T]) create(w http.ResponseWriter, r *http.Request, parent P, p *Payload) {
	item, err := h.s.Create(r.Context(), parent, p)
	if err != nil {
		h.api.writeError(w, r, err)
		return
	}
	c := &Context{Request: r, Prefix: h.prefix, Detail: true}
	w.Header().Set("Location", c.URL(h.s.Child.Path, h.s.Child.ID(item)))
	render.JSON(w, http.StatusCreated, h.s.Child.Render(c, item))
}
