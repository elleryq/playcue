package gateway

import (
	"context"
	"log/slog"
	"maps"
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/rbacapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/api/settingsapi"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/settings"
)

// Prefix 是 gateway API 的前綴。
const Prefix = "/api/gateway/v1/"

// Server 提供 gateway API 的 handler。
type Server struct {
	DB       identityapi.DB
	Users    *identity.Service
	RBAC     *rbac.Service
	Sessions *auth.Sessions
	Tokens   *auth.Tokens
	Settings *settings.Store
	// Environments 用來檢查設定中的 execution environment（ADR 0051）。
	Environments *executionenv.Service
	Logger       *slog.Logger

	api *resource.API
	ops *identityapi.Service
}

// Register 把 gateway API 掛到 mux。login/、logout/ 由 api 套件與 /api/login/ 共用處理。
func (s *Server) Register(mux *http.ServeMux) {
	s.api = resource.GatewayAPI(s.Logger)
	s.ops = &identityapi.Service{DB: s.DB, Users: s.Users, RBAC: s.RBAC, Sessions: s.Sessions, Tokens: s.Tokens}
	orgs, teams, users := s.organizations(), s.teams(), s.users()
	resource.Register(mux, s.api, Prefix, orgs)
	resource.Register(mux, s.api, Prefix, teams)
	resource.Register(mux, s.api, Prefix, users)
	resource.RegisterSubList(mux, s.api, Prefix, &resource.SubList[organization, team]{
		Name: "Organization Teams List", Parent: orgs, Child: teams, Path: "teams",
		Filter: func(o organization) query.Cond { return identity.TeamSchema.Eq("organization", o.ID) },
	})
	s.registerMembers(mux, orgs, teams, users)
	(&rbacapi.Server{API: s.api, Ops: s.ops}).Register(mux, Prefix)
	(&settingsapi.Server{API: s.api, Ops: s.ops, Settings: s.Settings, Environments: s.Environments}).Register(mux, Prefix)
	s.registerTokens(mux, users)
	s.registerActivity(mux)
	s.registerMe(mux, users)
	s.registerSession(mux)
	s.registerRoot(mux)
}

// currentUser 回傳發出請求的使用者。endpoint 已經確認請求通過驗證。
func currentUser(ctx context.Context) identity.User { return identityapi.CurrentUser(ctx) }

// actorID 回傳寫入 created_by／modified_by 的使用者 id。
func actorID(ctx context.Context) *int64 { return identityapi.ActorID(ctx) }

// userSummary 是 django-ansible-base 的 user_summary_fields。
type userSummary = identityapi.UserSummary

// userURL 回傳使用者的 url；id 為 nil 時回傳空字串。
func userURL(c *resource.Context, id *int64) string {
	if id == nil {
		return ""
	}
	return c.URL("users", *id)
}

// relatedLinks 回傳 related：created_by、modified_by 加上 extra。輸出時 key 依字母排序
// （encoding/json 的 map），與 DAB 的 related_fields 相同。
func relatedLinks(c *resource.Context, createdBy, modifiedBy *int64, extra map[string]string) map[string]string {
	m := map[string]string{}
	if u := userURL(c, createdBy); u != "" {
		m["created_by"] = u
	}
	if u := userURL(c, modifiedBy); u != "" {
		m["modified_by"] = u
	}
	maps.Copy(m, extra)
	return m
}

// 共同欄位的 OPTIONS 資訊（DRF 的 SimpleMetadata；label、help_text 沿用 django-ansible-base 的模型）。
func commonFields() []render.Field {
	ro := func(name, typ, label, help string) render.Field {
		return render.Field{Name: name, Info: render.FieldInfo{Type: typ, ReadOnly: true, Label: label, HelpText: help}}
	}
	return []render.Field{
		ro("id", "integer", "ID", ""),
		ro("url", "field", "Url", ""),
		ro("related", "field", "Related", ""),
		ro("summary_fields", "field", "Summary fields", ""),
		ro("created", "datetime", "Created", "The date/time this resource was created."),
		ro("created_by", "field", "Created by", "The user who created this resource."),
		ro("modified", "datetime", "Modified", "The date/time this resource was created."),
		ro("modified_by", "field", "Modified by", "The user who last modified this resource."),
	}
}

// serverError 記錄錯誤並回 500，給不經過 resource 的 handler 使用。
func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	render.ServerError(w, r, s.Logger, err)
}

// register 把 endpoint 掛到 gateway API 的前綴之下。
func register(mux *http.ServeMux, path string, e endpoint.Endpoint) {
	endpoint.Register(mux, Prefix+path, e)
}
