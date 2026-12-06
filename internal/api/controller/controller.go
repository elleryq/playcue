package controller

import (
	"log/slog"
	"net/http"
	"slices"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/settings"
)

// Prefixes 回傳 controller API 的兩個前綴（見 ADR 0003）。
func Prefixes() []string { return []string{"/api/v2/", "/api/controller/v2/"} }

// Server 提供 controller API 的 handler。
type Server struct {
	Version  string          // Playcue 的版本
	Node     string          // 這個行程的節點名稱
	Settings *settings.Store // 執行期設定
	Logger   *slog.Logger
}

// Register 把 controller API 掛到 mux 的 prefix 之下，prefix 以 / 結尾。
// 兩個前綴以同一個函式各掛一次（見 ADR 0015）。
func (s *Server) Register(mux *http.ServeMux, prefix string) {
	route(mux, prefix+"ping/{$}", map[string]http.HandlerFunc{http.MethodGet: s.ping})
}

// route 依方法註冊 handler，其他方法回應與 AWX 相同格式的 405。
// GET 的 pattern 也會處理 HEAD。
//
// 與 DRF 的差異：DRF 對 OPTIONS 回 200 與欄位 metadata（awx CLI 會用到），
// 目前還沒有實作，OPTIONS 會回 405（見 #16）。
func route(mux *http.ServeMux, pattern string, handlers map[string]http.HandlerFunc) {
	var allowed []string
	for method, h := range handlers {
		mux.HandleFunc(method+" "+pattern, h)
		allowed = append(allowed, method)
		if method == http.MethodGet {
			allowed = append(allowed, http.MethodHead)
		}
	}
	slices.Sort(allowed)
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		render.MethodNotAllowed(w, r, allowed)
	})
}
