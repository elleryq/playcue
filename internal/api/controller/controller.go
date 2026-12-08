package controller

import (
	"log/slog"
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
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
	endpoint.Register(mux, prefix+"ping/{$}", endpoint.Endpoint{
		Name:        "Ping",
		Description: "Return basic information about this instance. No authentication is required.",
		Handlers:    map[string]http.HandlerFunc{http.MethodGet: s.ping},
		Anonymous:   true,
	})
}
