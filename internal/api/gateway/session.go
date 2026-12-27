package gateway

import (
	"context"
	"errors"
	"math"
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
)

// SessionPath 是 session/ 的完整路徑；GET 不延長 session（ADR 0026），由 api 套件設定驗證器。
const SessionPath = Prefix + "session/"

// sessionJSON 是 session/ 的回應。
type sessionJSON struct {
	ExpiresInSeconds int64 `json:"expires_in_seconds"`
}

// registerSession 掛上 session/：GET 回剩餘時間（不延長），POST 延長後回剩餘時間。
// 只適用於 session 驗證，其他驗證方式回 404。
func (s *Server) registerSession(mux *http.ServeMux) {
	register(mux, "session/{$}", endpoint.Endpoint{
		Name: "Session",
		Handlers: map[string]http.HandlerFunc{
			http.MethodGet:  s.session,
			http.MethodPost: s.session,
		},
	})
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	id := auth.FromContext(r.Context()).Identity
	if id == nil || id.Session == nil {
		render.ObjectNotFound(w, r)
		return
	}
	sess := id.Session
	if r.Method == http.MethodPost {
		err := s.Sessions.Extend(r.Context(), sess)
		if errors.Is(err, core.ErrNotFound) {
			render.ObjectNotFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		// withAuth 可能已經送出延長前的 cookie，只留下這次的。
		w.Header().Del("Set-Cookie")
		http.SetCookie(w, s.Sessions.Cookie(sess))
	}
	// 剩餘時間以資料庫的時間計算，與過期、延長的判斷相同（#43）。
	secs := int64(math.Round(sess.Remaining.Seconds()))
	render.JSON(w, http.StatusOK, sessionJSON{ExpiresInSeconds: max(secs, 0)})
}

// registerMe 掛上 me/：分頁的列表，只有目前的使用者，與 controller API 的 me/ 相同。篩選、排序、
// 分頁與 users/ 的列表相同，只是沒有 POST（#71）。
func (s *Server) registerMe(mux *http.ServeMux, users *resource.Resource[user]) {
	me := *users
	me.Visible = func(ctx context.Context) (query.Cond, error) {
		return users.Schema.Eq("id", currentUser(ctx).ID), nil
	}
	resource.RegisterListView(mux, s.api, Prefix, "me/{$}", &resource.ListView[user]{
		Name: "Me", Schema: users.Schema,
		Resource: func(*http.Request) (*resource.Resource[user], error) { return &me, nil },
	})
}

// rootPaths 是根路徑列出的端點（key 依字母排序）。
var rootPaths = []string{"activitystream", "login", "logout", "me", "organizations", "role_definitions", "role_team_assignments",
	"role_user_assignments", "session", "settings", "teams", "tokens", "users"}

// registerRoot 掛上 /api/gateway/v1/：匿名，回已提供的端點。
func (s *Server) registerRoot(mux *http.ServeMux) {
	links := make(map[string]string, len(rootPaths))
	for _, p := range rootPaths {
		links[p] = Prefix + p + "/"
	}
	register(mux, "{$}", endpoint.Endpoint{
		Name:      "Root",
		Anonymous: true,
		Handlers: map[string]http.HandlerFunc{http.MethodGet: func(w http.ResponseWriter, _ *http.Request) {
			render.JSON(w, http.StatusOK, links)
		}},
	})
}
