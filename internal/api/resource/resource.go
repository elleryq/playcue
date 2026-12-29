package resource

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
)

// Resource 描述一種資源的端點：列表（<Path>/）與詳細頁（<Path>/<id 或 named URL>/）。
type Resource[T any] struct {
	// ListName、DetailName、Description 出現在 OPTIONS 的 metadata，
	// 例如 "Organization List"、"Organization Detail"。
	ListName    string
	DetailName  string
	Description string
	// Path 是 URL 中的名稱，例如 "organizations"。
	Path string
	// DetailOnly 表示只有詳細頁，沒有 <Path>/ 的列表；ListName 不使用。
	DetailOnly bool
	// Schema 是可以篩選與排序的欄位；Schema.Type 是物件的 type。
	Schema *query.Schema
	// Fields 是 OPTIONS 的 actions 所列的欄位，依 serializer 的欄位順序；nil 表示不輸出 actions。
	Fields []render.Field
	// DetailFields 是詳細頁的欄位，給詳細頁的 serializer 與列表不同時使用（例如建立後唯讀的欄位）；
	// nil 時使用 Fields。
	DetailFields []render.Field

	// List 回傳符合查詢的一頁資料（limit 小於 0 表示不限制），Count 回傳符合的筆數。
	// 詳細頁、named URL 與關聯子端點都透過這兩個函式查詢。
	List  func(ctx context.Context, q *query.Query, limit, offset int) ([]T, error)
	Count func(ctx context.Context, q *query.Query) (int64, error)
	// ListPage 不是 nil 時，列表與子端點以它取代 List，給內容依請求而不同的資源使用；詳細頁仍使用 List。
	ListPage func(r *http.Request, q *query.Query, limit, offset int) ([]T, error)
	// Visible 回傳使用者看得到的物件的條件（RBAC 的可見範圍）；回傳 nil 表示沒有限制。
	// 列表、詳細頁、named URL、子端點的父物件與子物件、associate 的對象都會套用，
	// List／Count 本身不需要再處理。nil 表示沒有限制。
	Visible func(ctx context.Context) (query.Cond, error)
	// CheckQuery 在解析之前檢查列表（含子端點）的查詢參數，給不支援但不能忽略的參數使用；
	// nil 表示不檢查。
	CheckQuery func(v url.Values) error
	// ID 回傳物件的 id。
	ID func(T) int64
	// Render 把物件轉成 API 的表示（欄位順序以 struct 定義）。
	Render func(c *Context, item T) any

	// Create 以請求內容建立物件；nil 表示不提供 POST。
	Create func(ctx context.Context, p *Payload) (T, error)
	// Update 以請求內容更新物件（p.Partial 為 true 時是 PATCH）；nil 表示不提供 PUT／PATCH。
	Update func(ctx context.Context, item T, p *Payload) (T, error)
	// Delete 刪除物件；nil 表示不提供 DELETE。
	Delete func(ctx context.Context, item T) error

	// CanCreate 與 CanUpdate 決定 OPTIONS 是否列出 POST（列表）與 PUT（詳細頁）的
	// actions（DRF 的 SimpleMetadata 與 AWX 的 determine_actions 都依權限決定）；
	// nil 表示有權限。實際的權限檢查在 Create／Update 中。
	CanCreate func(ctx context.Context) (bool, error)
	CanUpdate func(ctx context.Context, item T) (bool, error)

	// NamedURL 是 named URL 的格式：每一段的欄位路徑，例如 team 為
	// {{"name"}, {"organization__name"}}。nil 表示不支援 named URL。
	NamedURL [][]string
}

// Register 把資源的列表與詳細頁掛到 mux 的 prefix（以 / 結尾）之下。
//
// 回應的錯誤：查詢參數不正確 400、使用不允許的欄位 403、物件不存在 404、
// 驗證錯誤 400（DRF 格式），Create／Update／Delete 回傳 ErrPermissionDenied 時 403。
func Register[T any](mux *http.ServeMux, a *API, prefix string, res *Resource[T]) {
	if err := res.Schema.Check(); err != nil {
		panic("resource: " + err.Error())
	}
	h := &handlers[T]{api: a, prefix: prefix, res: res}

	list := map[string]http.HandlerFunc{http.MethodGet: h.list}
	if res.Create != nil {
		list[http.MethodPost] = h.create
	}
	listEndpoint := endpoint.Endpoint{
		Name:         res.ListName,
		Description:  res.Description,
		Handlers:     list,
		Actions:      res.actions(a, res.Fields, http.MethodGet, http.MethodPost, res.Create != nil, res.canCreate),
		OnError:      a.writeError,
		Types:        []string{res.Schema.Type},
		SearchFields: res.Schema.Search,
		MaxPageSize:  a.MaxPageSize,
	}
	if a.SimpleMetadata {
		listEndpoint.Types, listEndpoint.SearchFields, listEndpoint.MaxPageSize = nil, nil, 0
	}
	if !res.DetailOnly {
		endpoint.Register(mux, prefix+res.Path+"/{$}", listEndpoint)
	}

	detail := map[string]http.HandlerFunc{http.MethodGet: h.retrieve}
	if res.Update != nil {
		detail[http.MethodPut] = h.update
		detail[http.MethodPatch] = h.update
	}
	if res.Delete != nil {
		detail[http.MethodDelete] = h.destroy
	}
	detailEndpoint := endpoint.Endpoint{
		Name:        res.DetailName,
		Description: res.Description,
		Handlers:    detail,
		Actions:     res.actions(a, orFields(res.DetailFields, res.Fields), http.MethodGet, http.MethodPut, res.Update != nil, res.canUpdate),
		OnError:     a.writeError,
		Types:       []string{res.Schema.Type},
	}
	if a.SimpleMetadata {
		detailEndpoint.Types = nil
	}
	endpoint.Register(mux, prefix+res.Path+"/{key}/{$}", detailEndpoint)
}

// actions 回傳 OPTIONS 的 actions。AWX 的格式一定有 GET，SimpleMetadata 只有寫入的方法；
// 寫入的方法在 canWrite 為 true 且 allowed 回傳 true 時才列出。
// orFields 回傳 fields；nil 時回傳 fallback。
func orFields(fields, fallback []render.Field) []render.Field {
	if fields == nil {
		return fallback
	}
	return fields
}

func (res *Resource[T]) actions(a *API, fields []render.Field, read, write string, canWrite bool,
	allowed func(*http.Request) (bool, error),
) func(*http.Request) (any, error) {
	if fields == nil {
		return nil
	}
	check := allowed
	allowed = func(r *http.Request) (bool, error) {
		// 以 read 的 token 驗證時不能寫入（ADR 0032）。
		if id := auth.FromContext(r.Context()).Identity; id != nil && !id.Allows(write) {
			return false, nil
		}
		return check(r)
	}
	if a.SimpleMetadata {
		return func(r *http.Request) (any, error) {
			if !canWrite {
				return nil, nil
			}
			ok, err := allowed(r)
			if err != nil || !ok {
				return nil, err
			}
			return render.SimpleActions{write: fields}, nil
		}
	}
	m := render.FieldMap(fields)
	return func(r *http.Request) (any, error) {
		a := render.Actions{read: m}
		if !canWrite {
			return a, nil
		}
		// AWX 的 determine_actions：通過權限檢查時才列出寫入的方法。
		ok, err := allowed(r)
		if err != nil {
			return nil, err
		}
		if ok {
			a[write] = m
		}
		return a, nil
	}
}

// canCreate 回傳 OPTIONS 的列表是否列出 POST。
func (res *Resource[T]) canCreate(r *http.Request) (bool, error) {
	if res.CanCreate == nil {
		return true, nil
	}
	return res.CanCreate(r.Context())
}

// canUpdate 回傳 OPTIONS 的詳細頁是否列出 PUT：物件不存在或看不到時不列出（DRF 的
// determine_actions 略過 Http404）。
func (res *Resource[T]) canUpdate(r *http.Request) (bool, error) {
	item, err := res.lookup(r.Context(), r.PathValue("key"))
	if errorsIsNotFound(err) || errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if res.CanUpdate == nil {
		return true, nil
	}
	return res.CanUpdate(r.Context(), item)
}

type handlers[T any] struct {
	api    *API
	prefix string
	res    *Resource[T]
}

func (h *handlers[T]) context(r *http.Request) *Context {
	return &Context{Request: r, Prefix: h.prefix}
}

// detailContext 是詳細頁與建立的回應使用的 Context（AWX 只在這些回應輸出 related.named_url）。
func (h *handlers[T]) detailContext(r *http.Request) *Context {
	return &Context{Request: r, Prefix: h.prefix, Detail: true}
}

// list 處理列表的 GET。
func (h *handlers[T]) list(w http.ResponseWriter, r *http.Request) {
	q, err := h.res.parse(r)
	if err != nil {
		h.api.writeError(w, r, err)
		return
	}
	h.api.writePage(w, r, h.context(r), h.res, q)
}

// writePage 執行列表查詢並寫出一頁的結果（列表與關聯子端點共用）。
func (a *API) writePage(w http.ResponseWriter, r *http.Request, c *Context, res pageSource, q *query.Query) {
	v := r.URL.Query()
	_, countDisabled := v["count_disabled"]
	size := a.pageSize(v)

	count := int64(-1)
	if !countDisabled {
		n, err := res.count(r.Context(), q)
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		count = n
		q.SetCount(n)
	}
	page, err := pageNumber(v, count, size)
	if err != nil {
		render.JSON(w, http.StatusNotFound, render.Detail{Detail: err.Error()})
		return
	}
	results, err := res.page(r.Context(), c, q, size, (page-1)*size)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if countDisabled {
		render.JSON(w, http.StatusOK, resultsOnly{Results: results})
		return
	}
	next, previous := a.pageLinks(r, page, int64(page*size) < count)
	render.JSON(w, http.StatusOK, pageResponse{Count: count, Next: next, Previous: previous, Results: results})
}

// pageSource 讓 writePage 不需要知道資源的型別參數。
type pageSource interface {
	count(ctx context.Context, q *query.Query) (int64, error)
	page(ctx context.Context, c *Context, q *query.Query, limit, offset int) ([]any, error)
}

func (res *Resource[T]) count(ctx context.Context, q *query.Query) (int64, error) {
	return res.Count(ctx, q)
}

func (res *Resource[T]) page(ctx context.Context, c *Context, q *query.Query, limit, offset int) ([]any, error) {
	list := res.List
	if res.ListPage != nil {
		list = func(_ context.Context, q *query.Query, limit, offset int) ([]T, error) {
			return res.ListPage(c.Request, q, limit, offset)
		}
	}
	items, err := list(ctx, q, limit, offset)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(items))
	for i, it := range items {
		out[i] = res.Render(c, it)
	}
	return out, nil
}

// parse 解析列表的查詢參數，並套用可見範圍。
func (res *Resource[T]) parse(r *http.Request) (*query.Query, error) {
	v := r.URL.Query()
	if res.CheckQuery != nil {
		if err := res.CheckQuery(v); err != nil {
			return nil, err
		}
	}
	q, err := query.Parse(res.Schema, v)
	if err != nil {
		return nil, err
	}
	if err := res.scope(r.Context(), q); err != nil {
		return nil, err
	}
	return q, nil
}

// scope 在查詢加上可見範圍的條件。
func (res *Resource[T]) scope(ctx context.Context, q *query.Query) error {
	if res.Visible == nil {
		return nil
	}
	c, err := res.Visible(ctx)
	if err != nil {
		return err
	}
	if c != nil {
		q.And(c)
	}
	return nil
}

// lookup 依 URL 中的 key 找出物件：正整數是 id，其他依 named URL 查詢。
// 找不到、看不到或符合的不只一筆時回傳 ErrNotFound。
func (res *Resource[T]) lookup(ctx context.Context, key string) (T, error) {
	if id, err := strconv.ParseInt(key, 10, 64); err == nil && id > 0 && isDigits(key) {
		return res.byID(ctx, id)
	}
	if res.NamedURL == nil {
		return *new(T), ErrNotFound
	}
	conds, ok := namedURLConds(res.Schema, res.NamedURL, key)
	if !ok {
		return *new(T), ErrNotFound
	}
	return res.one(ctx, query.And(conds...))
}

// byID 依 id 找出物件。
func (res *Resource[T]) byID(ctx context.Context, id int64) (T, error) {
	return res.one(ctx, res.Schema.Eq("id", id))
}

// one 回傳符合條件且看得到的唯一物件；沒有或不只一筆時回傳 ErrNotFound。
func (res *Resource[T]) one(ctx context.Context, c query.Cond) (T, error) {
	var zero T
	q := query.New(res.Schema)
	q.And(c)
	if err := res.scope(ctx, q); err != nil {
		return zero, err
	}
	items, err := res.List(ctx, q, 2, 0)
	if err != nil {
		return zero, err
	}
	if len(items) != 1 {
		return zero, ErrNotFound
	}
	return items[0], nil
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// object 依路徑的 key 找出物件；找不到時已寫出回應，回傳 ok 為 false。
func (h *handlers[T]) object(w http.ResponseWriter, r *http.Request) (T, bool) {
	item, err := h.res.lookup(r.Context(), r.PathValue("key"))
	if err != nil {
		h.api.writeError(w, r, err)
		return item, false
	}
	return item, true
}

func (h *handlers[T]) retrieve(w http.ResponseWriter, r *http.Request) {
	item, ok := h.object(w, r)
	if !ok {
		return
	}
	render.JSON(w, http.StatusOK, h.res.Render(h.detailContext(r), item))
}

func (h *handlers[T]) create(w http.ResponseWriter, r *http.Request) {
	p := h.api.readPayload(w, r, false)
	if p == nil {
		return
	}
	item, err := h.res.Create(r.Context(), p)
	if err != nil {
		h.api.writeError(w, r, err)
		return
	}
	c := h.detailContext(r)
	// 與 DRF 的 CreateModelMixin 相同，Location 是物件的 url。
	w.Header().Set("Location", c.URL(h.res.Path, h.res.ID(item)))
	render.JSON(w, http.StatusCreated, h.res.Render(c, item))
}

func (h *handlers[T]) update(w http.ResponseWriter, r *http.Request) {
	item, ok := h.object(w, r)
	if !ok {
		return
	}
	p := h.api.readPayload(w, r, r.Method == http.MethodPatch)
	if p == nil {
		return
	}
	item, err := h.res.Update(r.Context(), item, p)
	if err != nil {
		h.api.writeError(w, r, err)
		return
	}
	render.JSON(w, http.StatusOK, h.res.Render(h.detailContext(r), item))
}

func (h *handlers[T]) destroy(w http.ResponseWriter, r *http.Request) {
	item, ok := h.object(w, r)
	if !ok {
		return
	}
	if err := h.res.Delete(r.Context(), item); err != nil {
		h.api.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// errorsIsNotFound 回傳 err 是否表示物件不存在。
func errorsIsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }
