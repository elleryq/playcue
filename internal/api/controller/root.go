package controller

import (
	"context"
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/query"
)

// rootPaths 是根路徑列出的端點：已提供的端點，順序同 AWX 的 ApiVersionRootView。
var rootPaths = []string{"ping", "settings", "me", "organizations", "users", "execution_environments", "projects", "project_updates", "teams", "credentials", "credential_types", "tokens",
	"inventory", "groups", "hosts", "job_templates", "jobs", "ad_hoc_commands", "activity_stream", "role_definitions", "role_user_assignments", "role_team_assignments"}

// registerRoot 掛上 /api/v2/：匿名，回已提供的端點（相對路徑，前綴與請求相同）。
func (s *Server) registerRoot(mux *http.ServeMux, prefix string) {
	l := make(links, len(rootPaths))
	for i, p := range rootPaths {
		path := p
		if p == "inventory" { // AWX 的 key 是單數
			path = "inventories"
		}
		l[i] = link{p, prefix + path + "/"}
	}
	endpoint.Register(mux, prefix+"{$}", endpoint.Endpoint{
		Name:      "Version 2",
		Anonymous: true,
		Handlers: map[string]http.HandlerFunc{http.MethodGet: func(w http.ResponseWriter, _ *http.Request) {
			render.JSON(w, http.StatusOK, l)
		}},
	})
}

// registerMe 掛上 me/：AWX 的 UserMeList（ListAPIView），範圍只有目前的使用者。篩選、排序、分頁
// 與 OPTIONS 都與 users/ 的列表相同，只是沒有 POST（#71）。
func (s *Server) registerMe(mux *http.ServeMux, prefix string, users *resource.Resource[user]) {
	me := *users
	me.Visible = func(ctx context.Context) (query.Cond, error) {
		return users.Schema.Eq("id", currentUser(ctx).ID), nil
	}
	resource.RegisterListView(mux, s.api, prefix, "me/{$}", &resource.ListView[user]{
		Name: "Me", Schema: users.Schema,
		Resource: func(*http.Request) (*resource.Resource[user], error) { return &me, nil },
	})
}
