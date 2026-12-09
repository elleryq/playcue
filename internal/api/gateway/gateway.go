// Package gateway 提供 gateway API（/api/gateway/v1/）的身分端點（ADR 0026）：
// 表示與權限檢查沿用 django-ansible-base。
package gateway

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/settings"
)

// Prefix 是 gateway API 的前綴。
const Prefix = "/api/gateway/v1/"

// DB 是開啟交易的連線（*pgxpool.Pool）。
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Server 提供 gateway API 的 handler。
type Server struct {
	DB       DB
	Users    *identity.Service
	RBAC     *rbac.Service
	Sessions *auth.Sessions
	Settings *settings.Store
	Logger   *slog.Logger

	api *resource.API
}

// Register 把 gateway API 掛到 mux。login/、logout/ 由 api 套件與 /api/login/ 共用處理。
func (s *Server) Register(mux *http.ServeMux) {
	s.api = resource.GatewayAPI(s.Logger)
	orgs, teams, users := s.organizations(), s.teams(), s.users()
	resource.Register(mux, s.api, Prefix, orgs)
	resource.Register(mux, s.api, Prefix, teams)
	resource.Register(mux, s.api, Prefix, users)
	resource.RegisterSubList(mux, s.api, Prefix, &resource.SubList[organization, team]{
		Name: "Organization Teams List", Parent: orgs, Child: teams, Path: "teams",
		Filter: func(o organization) query.Cond { return identity.TeamSchema.Eq("organization", o.ID) },
	})
	s.registerMe(mux, users)
	s.registerSession(mux)
	s.registerRoot(mux)
}

// currentUser 回傳發出請求的使用者。endpoint 已經確認請求通過驗證。
func currentUser(ctx context.Context) identity.User {
	if id := auth.FromContext(ctx).Identity; id != nil {
		return id.User
	}
	return identity.User{}
}

// actorID 回傳寫入 created_by／modified_by 的使用者 id。
func actorID(ctx context.Context) *int64 {
	u := currentUser(ctx)
	if u.ID == 0 {
		return nil
	}
	return &u.ID
}

// userSummary 是 django-ansible-base 的 user_summary_fields。
type userSummary struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

// common 是 CommonModelSerializer 的共同欄位與 summary_fields 需要的使用者摘要。
type common struct {
	createdBy, modifiedBy *userSummary
}

// summaries 查詢 ids 中的使用者摘要。
func (s *Server) summaries(ctx context.Context, ids []int64) (map[int64]*userSummary, error) {
	out := map[int64]*userSummary{}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return out, nil
	}
	q := query.New(identity.UserSchema)
	q.And(idIn(ids))
	users, err := s.Users.ListUsers(ctx, q, -1, 0)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		out[u.ID] = &userSummary{ID: u.ID, Username: u.Username, FirstName: u.FirstName, LastName: u.LastName}
	}
	return out, nil
}

// withCommon 為一頁的物件查詢 created_by、modified_by 的摘要。
func (s *Server) withCommon(ctx context.Context, n int, by func(i int) (created, modified *int64)) ([]common, error) {
	var ids []int64
	for i := range n {
		c, m := by(i)
		for _, p := range []*int64{c, m} {
			if p != nil {
				ids = append(ids, *p)
			}
		}
	}
	sum, err := s.summaries(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]common, n)
	for i := range n {
		c, m := by(i)
		if c != nil {
			out[i].createdBy = sum[*c]
		}
		if m != nil {
			out[i].modifiedBy = sum[*m]
		}
	}
	return out, nil
}

// idIn 是 id 在 ids 之中的條件。
func idIn(ids []int64) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		return t + ".id = ANY (" + arg(ids) + "::bigint[])"
	})
}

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
