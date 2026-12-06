package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/elleryq/playcue/internal/api/controller"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/settings"
)

// Options 是建立 API handler 需要的相依物件。
type Options struct {
	Version  string // Playcue 的版本
	Node     string // 這個行程的節點名稱，回報在 X-API-Node 與 ping
	Settings *settings.Store
	Logger   *slog.Logger
}

// NewHandler 建立 API 的 http.Handler。
func NewHandler(o Options) http.Handler {
	mux := http.NewServeMux()
	c := &controller.Server{Version: o.Version, Node: o.Node, Settings: o.Settings, Logger: o.Logger}
	for _, prefix := range controller.Prefixes() {
		c.Register(mux, prefix)
	}
	// /api/ 下沒有對應的路徑時，與 AWX 相同回 JSON 的 404（不帶 Allow）。
	mux.HandleFunc("/api/", render.NotFound)
	return withAPIHeaders(o.Node, mux)
}

// withAPIHeaders 加上 AWX 在每個 API 回應都會帶的 X-API-Node 與 X-API-Time。
func withAPIHeaders(node string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hw := &headerWriter{ResponseWriter: w, node: node, start: time.Now()}
		next.ServeHTTP(hw, r)
		// handler 沒有寫出任何內容時（隱含的 200），仍要帶上 header。
		if !hw.wroteHeader {
			hw.WriteHeader(http.StatusOK)
		}
	})
}

// headerWriter 在送出 header 前補上 X-API-* header。
type headerWriter struct {
	http.ResponseWriter
	node        string
	start       time.Time
	wroteHeader bool
}

func (w *headerWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		h := w.Header()
		h.Set("X-API-Node", w.node)
		h.Set("X-API-Time", fmt.Sprintf("%0.3fs", time.Since(w.start).Seconds()))
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *headerWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Flush 在送出前補上 header，再 flush 底層的 ResponseWriter。
func (w *headerWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap 讓 http.ResponseController 可以取得底層的 ResponseWriter。
func (w *headerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
