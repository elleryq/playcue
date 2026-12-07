package render

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
)

// MediaTypeJSON 是 API 回應與請求的 media type。
const MediaTypeJSON = "application/json"

// JSON 寫出 JSON 回應。
func JSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		// 只有程式錯誤（傳入不能 marshal 的型別）才會發生；各 handler 的測試會涵蓋。
		status = http.StatusInternalServerError
		body = []byte(`{"detail":"A server error occurred."}`)
	}
	w.Header().Set("Content-Type", MediaTypeJSON)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// Detail 是 DRF 錯誤回應的格式：{"detail": "..."}。
type Detail struct {
	Detail string `json:"detail"`
}

// MethodNotAllowed 回應 405，格式與 DRF 相同。Allow header 由呼叫端設定。
func MethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	JSON(w, http.StatusMethodNotAllowed, Detail{Detail: fmt.Sprintf("Method %q not allowed.", r.Method)})
}

// NotFound 回應 404，格式與 AWX 對 /api/ 下不存在的路徑的回應相同。
func NotFound(w http.ResponseWriter, _ *http.Request) {
	JSON(w, http.StatusNotFound, Detail{Detail: "The requested resource could not be found."})
}

// ServerError 記錄錯誤並回應 500。錯誤內容不會回傳給客戶端。
func ServerError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	logger.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	JSON(w, http.StatusInternalServerError, Detail{Detail: "A server error occurred."})
}

// BadRequest 回應 400 與 {"detail": detail}，對應 DRF 的 ParseError。
func BadRequest(w http.ResponseWriter, detail string) {
	JSON(w, http.StatusBadRequest, Detail{Detail: detail})
}

// Forbidden 回應 403 與 {"detail": detail}；detail 為空字串時使用 DRF 的預設訊息。
func Forbidden(w http.ResponseWriter, detail string) {
	if detail == "" {
		detail = "You do not have permission to perform this action."
	}
	JSON(w, http.StatusForbidden, Detail{Detail: detail})
}

// UnsupportedMediaType 回應 415，訊息與 DRF 相同。
func UnsupportedMediaType(w http.ResponseWriter, mediaType string) {
	JSON(w, http.StatusUnsupportedMediaType, Detail{Detail: fmt.Sprintf("Unsupported media type %q in request.", mediaType)})
}

// Msg 是 AWX 關聯子端點錯誤回應的格式：{"msg": "..."}。
type Msg struct {
	Msg string `json:"msg"`
}

// ValidationErrors 回應 400，內容為 DRF 驗證錯誤的格式：欄位名稱 → 錯誤訊息清單。
// 不屬於特定欄位的錯誤放在 nonFieldKey（AWX 為 "__all__"，DRF 預設為 "non_field_errors"）。
func ValidationErrors(w http.ResponseWriter, nonFieldKey string, fields map[string][]string, nonField []string) {
	body := make(map[string][]string, len(fields)+1)
	maps.Copy(body, fields)
	if len(nonField) > 0 {
		body[nonFieldKey] = nonField
	}
	JSON(w, http.StatusBadRequest, body)
}

// ObjectNotFound 回應 404，對應 DRF 的 Http404（例如詳細頁的物件不存在）：
// {"detail": "Not found."}。與 NotFound（/api/ 下沒有對應的路徑）的訊息不同。
func ObjectNotFound(w http.ResponseWriter, _ *http.Request) {
	JSON(w, http.StatusNotFound, Detail{Detail: "Not found."})
}
