// Package render 以 AWX（Django REST framework）相容的格式寫出 API 回應。
package render

import (
	"encoding/json"
	"fmt"
	"log/slog"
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
