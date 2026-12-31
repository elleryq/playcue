package resource

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
)

// API 是同一套 API（controller API 或 gateway API）中各資源共用的設定。
type API struct {
	// PageSize 是預設的每頁筆數，MaxPageSize 是 ?page_size= 的上限。
	PageSize    int
	MaxPageSize int
	// NonFieldErrorsKey 是驗證錯誤中不屬於特定欄位的錯誤所用的 key。
	NonFieldErrorsKey string
	// PreviousOmitsFirstPage 為 true 時，前一頁是第 1 頁的 previous 連結不帶 page 參數
	// （django-ansible-base 的 DefaultPaginator）；AWX 的 Pagination 則帶 page=1。
	PreviousOmitsFirstPage bool
	// SimpleMetadata 為 true 時 OPTIONS 採用 DRF 的 SimpleMetadata（django-ansible-base），
	// 否則採用 AWX 的 Metadata（見 render.SimpleActions 與 render.Actions）。
	SimpleMetadata bool
	Logger         *slog.Logger
}

// ControllerAPI 回傳 controller API（/api/v2/）的設定，與 AWX 相同：
// 每頁 25 筆、上限 200、非欄位錯誤的 key 為 __all__。
func ControllerAPI(logger *slog.Logger) *API {
	return &API{PageSize: 25, MaxPageSize: 200, NonFieldErrorsKey: "__all__", Logger: logger}
}

// GatewayAPI 回傳 gateway API（/api/gateway/v1/）的設定，採用 django-ansible-base
// 與 DRF 的預設值：每頁 50 筆、上限 200、非欄位錯誤的 key 為 non_field_errors。
func GatewayAPI(logger *slog.Logger) *API {
	return &API{
		PageSize: 50, MaxPageSize: 200, NonFieldErrorsKey: "non_field_errors",
		PreviousOmitsFirstPage: true, SimpleMetadata: true, Logger: logger,
	}
}

// Context 是 Render 取得請求資訊的方式，例如用來產生物件的 url 與 related 連結。
type Context struct {
	Request *http.Request
	// Prefix 是請求所在的 API 前綴，例如 /api/v2/ 或 /api/controller/v2/。
	// 物件的 url 與請求使用相同的前綴。
	Prefix string
	// Detail 表示這是詳細頁或建立、修改的回應（AWX 只在這些回應的 related 加上 named_url）。
	Detail bool
}

// URL 回傳物件的 URL，例如 c.URL("organizations", 1) 為 /api/v2/organizations/1/。
// 之後的 sub 會依序接在後面，例如 c.URL("organizations", 1, "users") 為
// /api/v2/organizations/1/users/。
func (c *Context) URL(path string, id int64, sub ...string) string {
	var b strings.Builder
	b.WriteString(c.Prefix + path + "/" + strconv.FormatInt(id, 10) + "/")
	for _, s := range sub {
		b.WriteString(s + "/")
	}
	return b.String()
}

// ErrNotFound 表示物件不存在（或看不到），回應 404。
var ErrNotFound = errors.New("not found")

// ErrPermissionDenied 表示沒有權限，回應 403 與 DRF 的預設訊息。
var ErrPermissionDenied = errors.New("permission denied")

// ErrMethodNotAllowed 表示物件目前的狀態不能執行這個動作（例如取消已經結束的工作），回應 405，同 AWX。
var ErrMethodNotAllowed = errors.New("method not allowed")

// PermissionError 是有內容的 403：Detail 不是空字串時回應 {"detail": Detail}，否則回應
// Fields（欄位 → 訊息），例如 django-ansible-base 對關聯物件沒有權限時的
// {"organization": ["You do not have permission to use this object."]}。
type PermissionError struct {
	Detail string
	Fields map[string][]string
}

func (e *PermissionError) Error() string { return "permission denied: " + e.Detail }

// BadRequestError 是 DRF 的 ParseError：回應 400 與 {"detail": Detail}，例如 AWX 在權限檢查時
// 遇到無法解析的關聯欄位（Bad data found in related field organization.）。
type BadRequestError struct {
	Detail string
}

func (e *BadRequestError) Error() string { return "bad request: " + e.Detail }

// MessagesError 是 DRF 在 serializer 的驗證以外以字串的 ValidationError 回應的 400：內容是只有訊息的
// 陣列，例如 ["Role is managed by the system"]。
type MessagesError struct {
	Messages []string
}

func (e *MessagesError) Error() string { return "bad request: " + strings.Join(e.Messages, "; ") }

// NestedError 是欄位本身為物件時的驗證錯誤，回應 400 的 {Field: Fields}，例如 AWX 的
// {"inputs": {"ssh_key_unlock": ["must be set when SSH key is encrypted."]}}。
type NestedError struct {
	Field  string
	Fields map[string][]string
}

func (e *NestedError) Error() string { return "validation failed: " + e.Field }

// ValidationError 是欄位驗證錯誤，回應 400，格式與 DRF 相同。與 core.ValidationError
// 是同一個型別（#32），資源回傳哪一個都相同；Error() 的欄位依名稱排序，順序固定。
type ValidationError = core.ValidationError

// FieldError 回傳只有一個欄位錯誤的 ValidationError。
func FieldError(field, msg string) *ValidationError { return core.FieldError(field, msg) }

// NonFieldError 回傳一個不屬於特定欄位的 ValidationError。
func NonFieldError(msg string) *ValidationError { return core.NonFieldError(msg) }

// writeError 依錯誤種類寫出回應；未知的錯誤記錄後回 500。
// core.ErrNotFound 和本套件的 ErrNotFound 相同處理（ValidationError 是同一個型別），
// 資源可以直接回傳 core 的錯誤。
func (a *API) writeError(w http.ResponseWriter, r *http.Request, err error) {
	ve, isValidation := errors.AsType[*ValidationError](err)
	ne, isNested := errors.AsType[*NestedError](err)
	me, isMessages := errors.AsType[*MessagesError](err)
	active, isActive := errors.AsType[*core.ActiveJobsError](err)
	switch {
	case isValidation:
		render.ValidationErrors(w, a.NonFieldErrorsKey, ve.Fields, ve.NonField)
	case isNested:
		render.JSON(w, http.StatusBadRequest, map[string]any{ne.Field: ne.Fields})
	case isMessages:
		render.JSON(w, http.StatusBadRequest, me.Messages)
	case errors.Is(err, ErrNotFound), errors.Is(err, core.ErrNotFound):
		render.ObjectNotFound(w, r)
	case errors.Is(err, core.ErrUnknownActor):
		// 操作期間 actor 被刪除（例如兩個管理者互相刪除）：視為驗證失效，不是伺服器錯誤。
		endpoint.WriteActorGone(w, r)
	case errors.Is(err, ErrPermissionDenied):
		render.Forbidden(w, "")
	case errors.Is(err, ErrMethodNotAllowed):
		render.MethodNotAllowed(w, r)
	case isActive:
		// 內容同 AWX 的 ActiveJobConflict。
		render.JSON(w, http.StatusConflict, map[string]any{"error": "Resource is being used by running jobs.", "active_jobs": active.Jobs})
	case isBadRequest(err):
		be, _ := errors.AsType[*BadRequestError](err)
		render.BadRequest(w, be.Detail)
	case isPermission(err):
		pe, _ := errors.AsType[*PermissionError](err)
		if pe.Detail != "" || pe.Fields == nil {
			render.Forbidden(w, pe.Detail)
		} else {
			render.JSON(w, http.StatusForbidden, pe.Fields)
		}
	default:
		if qe, ok := query.AsError(err); ok {
			if qe.Forbidden {
				render.Forbidden(w, qe.Detail)
			} else {
				render.BadRequest(w, qe.Detail)
			}
			return
		}
		render.ServerError(w, r, a.Logger, err)
	}
}

func isBadRequest(err error) bool {
	_, ok := errors.AsType[*BadRequestError](err)
	return ok
}

func isPermission(err error) bool {
	_, ok := errors.AsType[*PermissionError](err)
	return ok
}
