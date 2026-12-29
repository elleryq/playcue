package resource

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/query"
)

// pageResponse 是列表的回應，欄位與順序與 DRF 的 PageNumberPagination 相同。
type pageResponse struct {
	Count    int64   `json:"count"`
	Next     *string `json:"next"`
	Previous *string `json:"previous"`
	Results  []any   `json:"results"`
}

// resultsOnly 是 ?count_disabled 的回應：只有 results。
type resultsOnly struct {
	Results []any `json:"results"`
}

// errInvalidPage 表示 ?page= 不正確或超出範圍，回應 404 {"detail": "Invalid page."}。
type errInvalidPage struct{}

func (errInvalidPage) Error() string { return "Invalid page." }

// pageSize 對應 PageNumberPagination.get_page_size：?page_size= 必須是正整數，
// 超過上限時使用上限，不正確時使用預設值。
func (a *API) pageSize(v url.Values) int {
	if s := query.Last(v, "page_size"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return min(n, a.MaxPageSize)
		}
	}
	return a.PageSize
}

// pageNumber 對應 PageNumberPagination.get_page_number 與 Django Paginator.validate_number。
// count 小於 0 表示不計算筆數（?count_disabled），此時只有一頁。
func pageNumber(v url.Values, count int64, size int) (int, error) {
	pages := 1
	if count > 0 {
		pages = int((count + int64(size) - 1) / int64(size))
	}
	s := query.Last(v, "page")
	switch s {
	case "":
		return 1, nil
	case "last":
		return pages, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > pages {
		return 0, errInvalidPage{}
	}
	return n, nil
}

// pageLinks 回傳 next 與 previous 連結。與 AWX 相同，連結是相對路徑（含查詢參數），
// 查詢參數依名稱排序，超過上限的 page_size 換成上限。
func (a *API) pageLinks(r *http.Request, page int, hasNext bool) (next, previous *string) {
	link := func(p int) *string {
		v := r.URL.Query()
		if n, err := strconv.Atoi(query.Last(v, "page_size")); err == nil && n > a.MaxPageSize {
			v.Set("page_size", strconv.Itoa(a.MaxPageSize))
		}
		if p == 1 && a.PreviousOmitsFirstPage {
			v.Del("page")
		} else {
			v.Set("page", strconv.Itoa(p))
		}
		u := r.URL.EscapedPath()
		if q := v.Encode(); q != "" {
			u += "?" + q
		}
		return &u
	}
	if hasNext {
		next = link(page + 1)
	}
	if page > 1 {
		previous = link(page - 1)
	}
	return next, previous
}

// writeLimited 寫出 ?limit= 的回應：只有前幾筆。limit 不是正整數時使用預設的每頁筆數，同 AWX 的 LimitPagination。
func (a *API) writeLimited(w http.ResponseWriter, r *http.Request, c *Context, res pageSource, q *query.Query, limit string) {
	size := a.PageSize
	if n, err := strconv.Atoi(limit); err == nil && n > 0 {
		size = min(n, a.MaxPageSize)
	}
	results, err := res.page(r.Context(), c, q, size, 0)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	render.JSON(w, http.StatusOK, resultsOnly{Results: results})
}
