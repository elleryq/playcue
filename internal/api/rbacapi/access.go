package rbacapi

import (
	"context"
	"net/http"
	"strconv"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// accessRole 是授予權限的一筆指派（DAB 的 summarize_assignment_list）。
type accessRole struct {
	typ, name string
	roleID    int64
}

type accessRoleJSON struct {
	Type           string             `json:"type"`
	RoleDefinition accessRoleRoleJSON `json:"role_definition"`
}

type accessRoleRoleJSON struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

func renderAccessRoles(c *resource.Context, roles []accessRole) []accessRoleJSON {
	out := make([]accessRoleJSON, len(roles))
	for i, r := range roles {
		out[i] = accessRoleJSON{Type: r.typ, RoleDefinition: accessRoleRoleJSON{Name: r.name, URL: c.URL("role_definitions", r.roleID)}}
	}
	return out
}

// accessActor 是能存取物件的使用者或團隊；user 與 team 只有一個不是 nil。
type accessActor struct {
	id    int64
	user  *rbac.AccessUser
	team  *rbac.AccessTeam
	roles []accessRole
}

type accessRelated struct {
	Details string `json:"details"`
}

// userAccessJSON 與 teamAccessJSON 是 DAB 的 UserAccessListMixin 與 TeamAccessListMixin。
type userAccessJSON struct {
	ID          int64            `json:"id"`
	URL         string           `json:"url"`
	Related     accessRelated    `json:"related"`
	Username    string           `json:"username"`
	IsSuperuser bool             `json:"is_superuser"`
	FirstName   string           `json:"first_name"`
	LastName    string           `json:"last_name"`
	Roles       []accessRoleJSON `json:"object_role_assignments"`
}

type teamAccessJSON struct {
	ID           int64            `json:"id"`
	URL          string           `json:"url"`
	Related      accessRelated    `json:"related"`
	Name         string           `json:"name"`
	Organization int64            `json:"organization"`
	Roles        []accessRoleJSON `json:"object_role_assignments"`
}

// userAccessAssignmentJSON 是 DAB 的 UserAccessAssignmentSerializer。
type userAccessAssignmentJSON struct {
	userAssignmentJSON
	IntermediaryRoles []accessRoleJSON `json:"intermediary_roles"`
}

func userAccessFields() []render.Field {
	return []render.Field{
		readOnly("id", "integer", "ID", ""),
		readOnly("url", "field", "Url", ""),
		readOnly("related", "field", "Related", ""),
		readOnly("username", "string", "Username", ""),
		readOnly("is_superuser", "boolean", "Superuser status", ""),
		readOnly("first_name", "string", "First name", ""),
		readOnly("last_name", "string", "Last name", ""),
		readOnly("object_role_assignments", "field", "Object role assignments", ""),
	}
}

func teamAccessFields() []render.Field {
	return []render.Field{
		readOnly("id", "integer", "ID", ""),
		readOnly("url", "field", "Url", ""),
		readOnly("related", "field", "Related", ""),
		readOnly("name", "string", "Name", ""),
		readOnly("organization", "field", "Organization", ""),
		readOnly("object_role_assignments", "field", "Object role assignments", ""),
	}
}

func (s *Server) listUserAccess(ctx context.Context, q *query.Query, limit, offset int) ([]accessActor, error) {
	items, err := s.Ops.RBAC.ListAccessUsers(ctx, q, limit, offset)
	out := make([]accessActor, len(items))
	for i := range items {
		out[i] = accessActor{id: items[i].ID, user: &items[i]}
	}
	return out, err
}

func (s *Server) listTeamAccess(ctx context.Context, q *query.Query, limit, offset int) ([]accessActor, error) {
	items, err := s.Ops.RBAC.ListAccessTeams(ctx, q, limit, offset)
	out := make([]accessActor, len(items))
	for i := range items {
		out[i] = accessActor{id: items[i].ID, team: &items[i]}
	}
	return out, err
}

// registerAccess 掛上 role_<user|team>_access/<類型或 permission>/<id>/ 與其下的 <對象的 id>/。
func (s *Server) registerAccess(mux *http.ServeMux, prefix string, k *kind) {
	path := "role_" + k.field + "_access"
	resource.RegisterListView(mux, s.API, prefix, path+"/{type}/{id}/{$}", &resource.ListView[accessActor]{
		Name: k.title + " Access List", Schema: k.accessSchema,
		Resource: func(r *http.Request) (*resource.Resource[accessActor], error) { return s.accessList(r, k) },
	})
	resource.RegisterListView(mux, s.API, prefix, path+"/{type}/{id}/{actor}/{$}", &resource.ListView[assignment]{
		Name: k.title + " Access Assignment List", Schema: k.grantSchema,
		Resource: func(r *http.Request) (*resource.Resource[assignment], error) { return s.accessAssignments(r, k) },
	})
}

// access 解析路徑中的類型（或 permission）與物件。類型不正確、物件不存在或看不到時都是 ErrNotFound。
func (s *Server) access(r *http.Request) (rbac.Access, error) {
	contentType, perm, ok := rbac.ParseAccessSlug(r.PathValue("type"))
	id, idOK := pathID(r, "id")
	if !ok || !idOK {
		return rbac.Access{}, resource.ErrNotFound
	}
	a := rbac.Access{Object: rbac.Object{Type: contentType, ID: id}, Permission: perm}
	ok, err := s.Ops.RBAC.CanViewObject(r.Context(), identityapi.CurrentUser(r.Context()), a.Object)
	if err == nil && !ok {
		err = resource.ErrNotFound
	}
	return a, err
}

// pathID 取出路徑中的 id。DAB 也接受 ansible_id（UUID）；沒有 resource registry，視為不存在。
func pathID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseUint(r.PathValue(name), 10, 63)
	return int64(id), err == nil && id > 0
}

// accessList 是能存取物件的使用者或團隊。看得到物件就看得到全部，包括看不到的使用者與團隊（同 DAB）：
// 略過他們會讓人以為沒有其他人能存取。
func (s *Server) accessList(r *http.Request, k *kind) (*resource.Resource[accessActor], error) {
	a, err := s.access(r)
	if err != nil {
		return nil, err
	}
	details := []string{rbac.ContentTypeSlug(a.Object.Type), strconv.FormatInt(a.Object.ID, 10)}
	return &resource.Resource[accessActor]{
		Schema: k.accessSchemaOf(a), Fields: k.accessFields,
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]accessActor, error) {
			items, err := k.listAccess(ctx, q, limit, offset)
			if err != nil {
				return nil, err
			}
			ids := make([]int64, len(items))
			for i, it := range items {
				ids[i] = it.id
			}
			roles, err := s.accessRoles(ctx, k, a, ids)
			if err != nil {
				return nil, err
			}
			for i := range items {
				items[i].roles = roles[items[i].id]
			}
			return items, nil
		},
		Count:   k.countAccess,
		Visible: func(context.Context) (query.Cond, error) { return k.actors(a), nil },
		ID:      func(it accessActor) int64 { return it.id },
		Render: func(c *resource.Context, it accessActor) any {
			rel := accessRelated{Details: c.Prefix + "role_" + k.field + "_access/" + details[0] + "/" + details[1] + "/" + strconv.FormatInt(it.id, 10) + "/"}
			roles := renderAccessRoles(c, it.roles)
			if it.user != nil {
				return userAccessJSON{
					ID: it.id, URL: c.URL("users", it.id), Related: rel, Username: it.user.Username, IsSuperuser: it.user.IsSuperuser,
					FirstName: it.user.FirstName, LastName: it.user.LastName, Roles: roles,
				}
			}
			return teamAccessJSON{
				ID: it.id, URL: c.URL("teams", it.id), Related: rel, Name: it.team.Name, Organization: it.team.OrganizationID, Roles: roles,
			}
		},
	}, nil
}

// accessRoles 查詢 ids 中每個對象的授予 a 的指派，依指派的 id 排序。
func (s *Server) accessRoles(ctx context.Context, k *kind, a rbac.Access, ids []int64) (map[int64][]accessRole, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	q := query.New(k.schema)
	q.And(k.grants(a))
	q.And(query.SQL(func(arg func(any) string, t string) string {
		return t + "." + k.field + "_id = ANY (" + arg(ids) + "::bigint[])"
	}))
	items, err := k.list(ctx, q, -1, 0)
	if err != nil {
		return nil, err
	}
	roleIDs := make([]int64, len(items))
	for i, it := range items {
		roleIDs[i] = it.roleID
	}
	names, err := s.roleSummaries(ctx, roleIDs)
	if err != nil {
		return nil, err
	}
	out := map[int64][]accessRole{}
	for _, it := range items {
		if rd := names[it.roleID]; rd != nil { // 兩次查詢之間角色被刪除時略過
			out[it.targetID] = append(out[it.targetID], accessRole{typ: a.AssignmentType(it.contentType, it.objectID), name: rd.Name, roleID: rd.ID})
		}
	}
	return out, nil
}

// accessAssignments 是一個使用者或團隊授予物件權限的指派。使用者經由團隊取得權限時，intermediary_roles
// 是團隊的指派。
func (s *Server) accessAssignments(r *http.Request, k *kind) (*resource.Resource[assignment], error) {
	a, err := s.access(r)
	if err != nil {
		return nil, err
	}
	actor, ok := pathID(r, "actor")
	if !ok {
		return nil, resource.ErrNotFound
	}
	if err := s.accessActorExists(r.Context(), k, a, actor); err != nil {
		return nil, err
	}
	res := s.assignments(k)
	res.Create, res.Delete = nil, nil
	res.Schema = k.grantSchema
	res.Visible = func(context.Context) (query.Cond, error) {
		return query.And(k.grants(a), k.grantSchema.Eq(k.field, actor)), nil
	}
	if k.field != "user" {
		return res, nil
	}
	res.Fields = append(res.Fields, readOnly("intermediary_roles", "field", "Intermediary roles", ""))
	list, render := res.List, res.Render
	res.List = func(ctx context.Context, q *query.Query, limit, offset int) ([]assignment, error) {
		items, err := list(ctx, q, limit, offset)
		if err != nil {
			return nil, err
		}
		var teams []int64
		for _, it := range items {
			if it.contentType != nil && *it.contentType == rbac.TypeTeam && it.objectID != nil {
				teams = append(teams, *it.objectID)
			}
		}
		via, err := s.accessRoles(ctx, s.teamKind(), a, teams)
		if err != nil {
			return nil, err
		}
		for i, it := range items {
			if it.contentType != nil && *it.contentType == rbac.TypeTeam && it.objectID != nil {
				items[i].via = via[*it.objectID]
			}
		}
		return items, nil
	}
	res.Render = func(c *resource.Context, it assignment) any {
		return userAccessAssignmentJSON{render(c, it).(userAssignmentJSON), renderAccessRoles(c, it.via)}
	}
	return res, nil
}

// accessActorExists 在對象不存在時回傳 ErrNotFound。看不到而且沒有權限的對象也是：他不在上一層的
// 列表中，不透露他是否存在。
func (s *Server) accessActorExists(ctx context.Context, k *kind, a rbac.Access, id int64) error {
	ok, err := k.visible(ctx, id)
	if err != nil || ok {
		return err
	}
	n, err := k.countAccess(ctx, byID(k.accessSchema, id, k.actors(a)))
	if err == nil && n == 0 {
		err = resource.ErrNotFound
	}
	return err
}
