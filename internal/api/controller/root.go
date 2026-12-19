package controller

import (
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/query"
)

// rootPaths 是根路徑列出的端點：已提供的端點，順序同 AWX 的 ApiVersionRootView。
var rootPaths = []string{"ping", "me", "organizations", "users", "teams", "tokens",
	"activity_stream", "role_definitions", "role_user_assignments", "role_team_assignments"}

// registerRoot 掛上 /api/v2/：匿名，回已提供的端點（相對路徑，前綴與請求相同）。
func (s *Server) registerRoot(mux *http.ServeMux, prefix string) {
	l := make(links, len(rootPaths))
	for i, p := range rootPaths {
		l[i] = link{p, prefix + p + "/"}
	}
	endpoint.Register(mux, prefix+"{$}", endpoint.Endpoint{
		Name:      "Version 2",
		Anonymous: true,
		Handlers: map[string]http.HandlerFunc{http.MethodGet: func(w http.ResponseWriter, _ *http.Request) {
			render.JSON(w, http.StatusOK, l)
		}},
	})
}

// mePage 是 me/ 的回應：只有一頁，與 AWX 的分頁格式相同。
type mePage struct {
	Count    int     `json:"count"`
	Next     *string `json:"next"`
	Previous *string `json:"previous"`
	Results  []any   `json:"results"`
}

// registerMe 掛上 me/：分頁的列表，只有目前的使用者（AWX 的 UserMeList）。
func (s *Server) registerMe(mux *http.ServeMux, prefix string, users *resource.Resource[user]) {
	endpoint.Register(mux, prefix+"me/{$}", endpoint.Endpoint{
		Name: "Me",
		Handlers: map[string]http.HandlerFunc{http.MethodGet: func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			q := query.New(users.Schema)
			q.And(users.Schema.Eq("id", currentUser(ctx).ID))
			items, err := users.List(ctx, q, 1, 0)
			if err != nil {
				render.ServerError(w, r, s.Logger, err)
				return
			}
			c := &resource.Context{Request: r, Prefix: prefix}
			results := make([]any, len(items))
			for i, u := range items {
				results[i] = users.Render(c, u)
			}
			render.JSON(w, http.StatusOK, mePage{Count: len(results), Results: results})
		}},
	})
}
