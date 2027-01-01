package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/elleryq/playcue/internal/api/controller"
	"github.com/elleryq/playcue/internal/api/gateway"
	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/settings"
)

// Options 是建立 API handler 需要的相依物件。
type Options struct {
	Version  string // Playcue 的版本
	Node     string // 這個行程的節點名稱，回報在 X-API-Node 與 ping
	Settings *settings.Store
	Users    *identity.Service
	RBAC     *rbac.Service
	Sessions *auth.Sessions
	Tokens   *auth.Tokens
	// Credentials 的讀寫（ADR 0044）。
	Credentials *credential.Service
	// Inventories 的讀寫（ADR 0045）。
	Inventories *inventory.Service
	// Environments 是 execution environment 的讀寫（ADR 0050）。
	Environments *executionenv.Service
	// Projects 是 project 與 project update 的讀寫（ADR 0052）。
	Projects *project.Service
	// JobTemplates 是 job template 與 job 的讀寫（ADR 0053）。
	JobTemplates *jobtemplate.Service
	// AdHocCommands 是 ad hoc command 的讀寫（ADR 0055）。
	AdHocCommands *adhoc.Service
	// Limiter 限制以帳密驗證的失敗次數（ADR 0041）；nil 表示不限制。
	Limiter *auth.Limiter
	// DB 開啟需要交易的寫入（例如同時修改使用者與密碼）。
	DB     identityapi.DB
	Logger *slog.Logger
}

// NewHandler 建立 API 的 http.Handler。
func NewHandler(o Options) http.Handler { return newHandler(o) }

// newHandler 建立 API 的 http.Handler；register 讓測試加上自己的 endpoint。
func newHandler(o Options, register ...func(*http.ServeMux)) http.Handler {
	csrf := &auth.CSRF{Settings: o.Settings, Logger: o.Logger}
	// 驗證失敗的 log 在這個副本中節流，Basic、token 與 session 登入共用（ADR 0041、#33）。
	failures := auth.NewFailureLog()
	chain := auth.Chain{
		// 先看 Authorization header，再看 session cookie（ADR 0024）。
		&auth.Basic{Users: o.Users, Settings: o.Settings, Logger: o.Logger, Limiter: o.Limiter, Failures: failures},
		&auth.TokenAuth{Tokens: o.Tokens, Users: o.Users, Logger: o.Logger, Failures: failures},
		&auth.SessionAuth{
			Sessions: o.Sessions, Users: o.Users, Settings: o.Settings, CSRF: csrf,
			// 查詢剩餘時間不延長 session（ADR 0026）。
			NoRefresh: func(r *http.Request) bool {
				return r.URL.Path == gateway.SessionPath && r.Method != http.MethodPost
			},
		},
	}

	mux := http.NewServeMux()
	c := &controller.Server{
		Version: o.Version, Node: o.Node, Settings: o.Settings,
		DB: o.DB, Users: o.Users, RBAC: o.RBAC, Sessions: o.Sessions, Tokens: o.Tokens, Credentials: o.Credentials, Inventories: o.Inventories, Environments: o.Environments, Projects: o.Projects, JobTemplates: o.JobTemplates, AdHocCommands: o.AdHocCommands, Logger: o.Logger,
	}
	for _, prefix := range controller.Prefixes() {
		c.Register(mux, prefix)
	}
	g := &gateway.Server{
		DB: o.DB, Users: o.Users, RBAC: o.RBAC, Sessions: o.Sessions, Tokens: o.Tokens, Settings: o.Settings,
		Environments: o.Environments, Logger: o.Logger,
	}
	g.Register(mux)
	l := &loginHandler{users: o.Users, sessions: o.Sessions, settings: o.Settings, csrf: csrf, limiter: o.Limiter, failures: failures, logger: o.Logger}
	for _, prefix := range loginPrefixes {
		mux.HandleFunc(prefix+"login/{$}", l.login)
		mux.HandleFunc(prefix+"logout/{$}", l.logout)
	}
	for _, f := range register {
		f(mux)
	}
	// /api/ 下沒有對應的路徑時，與 AWX 相同回 JSON 的 404（不帶 Allow）。
	mux.HandleFunc("/api/", render.NotFound)
	return withAPIHeaders(o.Node, withNode(o.Node, withAuth(chain, o.Sessions, o.Logger, mux)))
}

// withNode 把節點名稱放進 context，寫入稽核紀錄（ADR 0033）。
func withNode(node string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(audit.WithNode(r.Context(), node)))
	})
}

// productName 是 X-API-Product-Name 的值。不送 X-API-Product-Version：awx.awx 收到版本時，會對名稱不是 AWX 的
// 產品顯示警告（ADR 0054）。
const productName = "Playcue"

// withAPIHeaders 加上 AWX 在每個 API 回應都會帶的 X-API-Product-Name、X-API-Node 與 X-API-Time。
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
		h.Set("X-API-Product-Name", productName)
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
