package controller

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/rbacapi"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/api/settingsapi"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/settings"
)

// Prefixes 回傳 controller API 的兩個前綴（見 ADR 0003）。
func Prefixes() []string { return []string{"/api/v2/", "/api/controller/v2/"} }

// Server 提供 controller API 的 handler。
type Server struct {
	Version  string          // Playcue 的版本
	Node     string          // 這個行程的節點名稱
	Settings *settings.Store // 執行期設定
	DB       identityapi.DB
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
	Logger        *slog.Logger

	api *resource.API
	ops *identityapi.Service
}

// Register 把 controller API 掛到 mux 的 prefix 之下，prefix 以 / 結尾。
// 兩個前綴以同一個函式各掛一次（見 ADR 0015）。
func (s *Server) Register(mux *http.ServeMux, prefix string) {
	if s.api == nil {
		s.api = resource.ControllerAPI(s.Logger)
		s.ops = &identityapi.Service{DB: s.DB, Users: s.Users, RBAC: s.RBAC, Sessions: s.Sessions, Tokens: s.Tokens}
	}
	endpoint.Register(mux, prefix+"ping/{$}", endpoint.Endpoint{
		Name:        "Ping",
		Description: "Return basic information about this instance. No authentication is required.",
		Handlers:    map[string]http.HandlerFunc{http.MethodGet: s.ping},
		Anonymous:   true,
	})
	s.registerRoot(mux, prefix)

	orgs, teams, users, creds := s.organizations(), s.teams(), s.users(), s.credentials()
	resource.Register(mux, s.api, prefix, orgs)
	resource.Register(mux, s.api, prefix, teams)
	resource.Register(mux, s.api, prefix, users)
	s.registerMe(mux, prefix, users)
	s.registerTokens(mux, prefix, users)
	s.registerCredentials(mux, prefix, creds, orgs, teams, users)
	activity := s.registerActivity(mux, prefix, orgs, teams, users, creds)
	invs, hosts, groups := s.registerInventories(mux, prefix, orgs, activity)
	s.registerEEs(mux, prefix, orgs, activity)
	s.registerProjects(mux, prefix, orgs, activity)
	s.registerJobTemplates(mux, prefix, jobParents{orgs, creds, invs, hosts, groups}, activity)
	s.registerAdHocCommands(mux, prefix, invs, activity)
	(&rbacapi.Server{API: s.api, Ops: s.ops, ObjectDescription: true}).Register(mux, prefix)
	(&settingsapi.Server{API: s.api, Ops: s.ops, Settings: s.Settings, Environments: s.Environments}).Register(mux, prefix)

	orgObject := func(o organization) rbac.Object { return rbac.Object{Type: rbac.TypeOrganization, ID: o.ID} }
	resource.RegisterSubList(mux, s.api, prefix,
		memberList(s, "Organization Users List", orgs, users, "users", rbac.OrganizationMember, orgObject))
	resource.RegisterSubList(mux, s.api, prefix,
		memberList(s, "Organization Admins List", orgs, users, "admins", rbac.OrganizationAdmin, orgObject))
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[organization, team]{
		Name: "Organization Teams List", Parent: orgs, Child: teams, Path: "teams",
		Filter: func(o organization) query.Cond { return identity.TeamSchema.Eq("organization", o.ID) },
		Create: s.createOrganizationTeam,
		CanCreate: func(ctx context.Context, o organization) (bool, error) {
			return s.canManageTeam(ctx, rbac.AddTeam, orgObject(o))
		},
	})
	resource.RegisterSubList(mux, s.api, prefix,
		memberList(s, "Team Users List", teams, users, "users", rbac.TeamMember,
			func(t team) rbac.Object { return rbac.Object{Type: rbac.TypeTeam, ID: t.ID} }))
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[user, organization]{
		Name: "User Organizations List", Parent: users, Child: orgs, Path: "organizations",
		Filter: func(u user) query.Cond {
			return rbac.DirectObjects(u.ID, rbac.TypeOrganization, rbac.OrganizationMember)
		},
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[user, organization]{
		Name: "User Admin Of Organizations List", Parent: users, Child: orgs, Path: "admin_of_organizations",
		Filter: func(u user) query.Cond {
			return rbac.DirectObjects(u.ID, rbac.TypeOrganization, rbac.OrganizationAdmin)
		},
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[user, team]{
		Name: "User Teams List", Parent: users, Child: teams, Path: "teams",
		Filter: func(u user) query.Cond {
			return rbac.DirectObjects(u.ID, rbac.TypeTeam, rbac.TeamMember, rbac.TeamAdmin)
		},
	})
}
