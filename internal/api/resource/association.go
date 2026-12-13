package resource

import (
	"context"
	"fmt"
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/query"
)

// Association 是關聯子端點之下的 associate/ 與 disassociate/，對應 django-ansible-base 的
// AssociationResourceRouter：POST {"instances": [id, ...]} 一次處理多個子物件，成功時 204。
type Association[P, T any] struct {
	// ChildName 是子物件的複數名稱，出現在 OPTIONS 的說明，例如 "users"。
	ChildName string
	// Allowed 回傳使用者能不能修改 parent 的關聯；在驗證請求的內容之前檢查，不能時 403。
	Allowed func(ctx context.Context, parent P) (bool, error)
	// Set 加入（on 為 true）或移除子物件；全部成功或全部不變。children 沒有重複，依請求中的順序。
	Set func(ctx context.Context, parent P, children []T, on bool) error
}

// maxInstances 是一次可以加入或移除的子物件數。處理期間會鎖住這些物件，不能沒有上限（ADR 0031）。
const maxInstances = 1000

// InstanceNotFound 是 instances 中的子物件不存在（或看不到），或要移除但不在關聯中的錯誤，訊息同 DAB。
func InstanceNotFound(id int64, on bool) error {
	msg := fmt.Sprintf(`Invalid pk "%d" - object does not exist`, id)
	if !on {
		msg += " or is not associated with parent object"
	}
	return FieldError("instances", msg+".")
}

// registerAssociation 把 associate/ 與 disassociate/ 掛到子端點之下。
func registerAssociation[P, T any](mux *http.ServeMux, a *API, prefix string, s *SubList[P, T]) {
	h := &subHandlers[P, T]{api: a, prefix: prefix, s: s}
	path := prefix + s.Parent.Path + "/{key}/" + s.Path
	for _, on := range []bool{true, false} {
		name, action, help := "Associate", "associate", "A list of "+s.Association.ChildName+" to add to this relationship."
		if !on {
			name, action, help = "Disassociate", "disassociate", "A list of "+s.Association.ChildName+" to remove from this relationship."
		}
		fields := &Resource[T]{Fields: []render.Field{{
			Name: "instances", Info: render.FieldInfo{Type: "field", Required: true, Label: "Instances", HelpText: help},
		}}}
		e := endpoint.Endpoint{
			Name:     name,
			Handlers: map[string]http.HandlerFunc{http.MethodPost: func(w http.ResponseWriter, r *http.Request) { h.associate(w, r, on) }},
			Actions: func(r *http.Request) (any, error) {
				parent, err := s.Parent.lookup(r.Context(), r.PathValue("key"))
				if err != nil {
					return nil, err
				}
				return fields.actions(a, fields.Fields, http.MethodGet, http.MethodPost, true, func(r *http.Request) (bool, error) {
					return s.Association.Allowed(r.Context(), parent)
				})(r)
			},
			OnError: a.writeError,
		}
		endpoint.Register(mux, path+"/"+action+"/{$}", e)
	}
}

// associate 處理 associate/（on 為 true）與 disassociate/ 的 POST。順序同 DAB：父物件（404）、權限
// （403）、內容（400）。
func (h *subHandlers[P, T]) associate(w http.ResponseWriter, r *http.Request, on bool) {
	parent, ok := h.parent(w, r)
	if !ok {
		return
	}
	if ok, err := h.s.Association.Allowed(r.Context(), parent); err != nil || !ok {
		if err == nil {
			err = ErrPermissionDenied
		}
		h.api.writeError(w, r, err)
		return
	}
	p := h.api.readPayload(w, r, false)
	if p == nil {
		return
	}
	children, err := h.instances(r.Context(), p, parent, on)
	if err == nil {
		err = h.s.Association.Set(r.Context(), parent, children, on)
	}
	if err != nil {
		h.api.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// instances 取出請求的子物件。加入時要看得到，看不到與不存在的錯誤相同；移除時要在關聯中，不看可見範圍
// （同 DAB）：可以修改 parent 關聯的人，要能移除平常看不到的成員。
func (h *subHandlers[P, T]) instances(ctx context.Context, p *Payload, parent P, on bool) ([]T, error) {
	ids, ok := p.Refs("instances")
	if !ok {
		return nil, p.Err()
	}
	if len(ids) == 0 {
		if on {
			return nil, FieldError("instances", "Please pass in one or more instances to associate")
		}
		return nil, FieldError("instances", "Please pass in one or more instances to disassociate")
	}
	if len(ids) > maxInstances {
		// 訊息同 DRF 的 ListField(max_length)。
		return nil, FieldError("instances", fmt.Sprintf("Ensure this field has no more than %d elements.", maxInstances))
	}
	q := query.New(h.s.Child.Schema)
	q.And(query.SQL(func(arg func(any) string, t string) string { return t + ".id = ANY (" + arg(ids) + "::bigint[])" }))
	if !on {
		q.And(h.s.Filter(parent))
	} else if err := h.s.Child.scope(ctx, q); err != nil {
		return nil, err
	}
	items, err := h.s.Child.List(ctx, q, -1, 0)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]T, len(items))
	for _, it := range items {
		byID[h.s.Child.ID(it)] = it
	}
	out := make([]T, 0, len(items))
	seen := make(map[int64]bool, len(items))
	for _, id := range ids {
		it, found := byID[id]
		switch {
		case !found:
			return nil, InstanceNotFound(id, on)
		case !seen[id]:
			seen[id] = true
			out = append(out, it)
		}
	}
	return out, nil
}
