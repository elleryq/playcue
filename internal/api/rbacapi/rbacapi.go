// Package rbacapi 是 RBAC 的端點：role_definitions/、role_user_assignments/、role_team_assignments/
// （ADR 0030），以及 role_user_access/、role_team_access/（ADR 0031）。controller API 與 gateway API 都採用 django-ansible-base 的 view，表示相同，所以兩套 API
// 共用這裡的實作，分頁、錯誤格式與 OPTIONS 依各自的 resource.API。
package rbacapi

import (
	"context"
	"net/http"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// Server 提供 RBAC 的端點。
type Server struct {
	API *resource.API
	Ops *identityapi.Service
	// ObjectDescription 為 true 時，summary_fields 的團隊與 content_object 含有 description（AWX 的
	// SUMMARIZABLE_FK_FIELDS）；gateway（DAB 的 NamedCommonModel）只有 id 與 name。
	ObjectDescription bool
}

// Register 把端點掛到 mux 的 prefix 之下。
func (s *Server) Register(mux *http.ServeMux, prefix string) {
	roles := s.roleDefinitions()
	userKind, teamKind := s.userKind(), s.teamKind()
	users, teams := s.assignments(userKind), s.assignments(teamKind)
	resource.Register(mux, s.API, prefix, roles)
	resource.Register(mux, s.API, prefix, users)
	resource.Register(mux, s.API, prefix, teams)
	resource.RegisterSubList(mux, s.API, prefix, &resource.SubList[roleDefinition, assignment]{
		Name: "Role Definition User Assignments List", Parent: roles, Child: users, Path: "user_assignments",
		Filter: func(rd roleDefinition) query.Cond { return rbac.UserAssignmentSchema.Eq("role_definition", rd.ID) },
	})
	resource.RegisterSubList(mux, s.API, prefix, &resource.SubList[roleDefinition, assignment]{
		Name: "Role Definition Team Assignments List", Parent: roles, Child: teams, Path: "team_assignments",
		Filter: func(rd roleDefinition) query.Cond { return rbac.TeamAssignmentSchema.Eq("role_definition", rd.ID) },
	})
	s.registerAccess(mux, prefix, userKind)
	s.registerAccess(mux, prefix, teamKind)
}

// objectSummary 是 summary_fields 中的團隊或 content_object。
type objectSummary struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

func (s *Server) summary(o rbac.ObjectSummary) *objectSummary {
	sum := &objectSummary{ID: o.ID, Name: o.Name}
	if s.ObjectDescription {
		sum.Description = &o.Description
	}
	return sum
}

// requireSuperuser 是 DAB 的 RoleDefinitionPermissions：登入的使用者都能讀取，只有 superuser 能寫入。
func requireSuperuser(_ context.Context, _ *rbac.Service, actor identity.User) error {
	if !actor.IsSuperuser {
		return resource.ErrPermissionDenied
	}
	return nil
}

// allowed 把權限判斷的結果轉成錯誤：沒有權限時 403。
func allowed(ok bool, err error) error {
	if err == nil && !ok {
		return resource.ErrPermissionDenied
	}
	return err
}

// optionalURL 回傳關聯物件的 url；id 為 nil 時是空字串（輸出時省略）。
func optionalURL(c *resource.Context, path string, id *int64) string {
	if id == nil {
		return ""
	}
	return c.URL(path, *id)
}

// reload 以資源的 List 讀取一個物件，不套用可見範圍：寫入之後的回應。
func reload[T any](ctx context.Context, res *resource.Resource[T], id int64) (T, error) {
	q := query.New(res.Schema)
	q.And(res.Schema.Eq("id", id))
	items, err := res.List(ctx, q, 1, 0)
	if err != nil || len(items) == 0 {
		var zero T
		if err == nil {
			err = resource.ErrNotFound
		}
		return zero, err
	}
	return items[0], nil
}

// readOnly 與 field 是 OPTIONS 的欄位資訊；label、help_text 沿用 DAB 的模型。
func readOnly(name, typ, label, help string) render.Field {
	return render.Field{Name: name, Info: render.FieldInfo{Type: typ, ReadOnly: true, Label: label, HelpText: help}}
}

func field(name string, info render.FieldInfo) render.Field {
	return render.Field{Name: name, Info: info}
}
