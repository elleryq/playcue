package rbacapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// assignment 是使用者或團隊的角色指派，以及它的關聯物件的摘要。
type assignment struct {
	id, roleID, targetID int64
	contentType          *string
	objectID             *int64
	created              time.Time
	createdByID          *int64

	createdBy *identityapi.UserSummary
	role      *roleSummary
	target    any
	object    *objectSummary

	// via 是 intermediary_roles，只有 role_user_access 的指派列表使用。
	via []accessRole
}

// roleSummary 是 DAB 的 RoleDefinition.summary_fields。
type roleSummary struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Managed     bool   `json:"managed"`
}

// assignmentJSON 是兩種指派共同的欄位（DAB 的 ASSIGNMENT_FIELDS）。object_id 是字串，同 DAB 的 TextField；
// 沒有 resource registry，*_ansible_id 一律為 null。
type assignmentJSON struct {
	ID              int64             `json:"id"`
	URL             string            `json:"url"`
	Related         assignmentRelated `json:"related"`
	SummaryFields   assignmentSummary `json:"summary_fields"`
	Created         time.Time         `json:"created"`
	CreatedBy       *int64            `json:"created_by"`
	ContentType     *string           `json:"content_type"`
	ObjectID        *string           `json:"object_id"`
	ObjectAnsibleID *string           `json:"object_ansible_id"`
	RoleDefinition  int64             `json:"role_definition"`
}

type userAssignmentJSON struct {
	assignmentJSON
	User          int64   `json:"user"`
	UserAnsibleID *string `json:"user_ansible_id"`
}

type teamAssignmentJSON struct {
	assignmentJSON
	Team          int64   `json:"team"`
	TeamAnsibleID *string `json:"team_ansible_id"`
}

type assignmentRelated struct {
	CreatedBy      string `json:"created_by,omitempty"`
	RoleDefinition string `json:"role_definition"`
	Team           string `json:"team,omitempty"`
	User           string `json:"user,omitempty"`
	ContentObject  string `json:"content_object,omitempty"`
}

type assignmentSummary struct {
	CreatedBy      *identityapi.UserSummary `json:"created_by,omitempty"`
	RoleDefinition *roleSummary             `json:"role_definition,omitempty"`
	User           any                      `json:"user,omitempty"`
	Team           any                      `json:"team,omitempty"`
	ContentObject  *objectSummary           `json:"content_object,omitempty"`
}

// objectPaths 是 RBAC 物件在 URL 中的名稱。
var objectPaths = map[string]string{
	rbac.TypeOrganization: "organizations",
	rbac.TypeTeam:         "teams",
	rbac.TypeCredential:   "credentials",
	rbac.TypeInventory:    "inventories",

	rbac.TypeExecutionEnvironment: "execution_environments",
	rbac.TypeProject:              "projects",
	rbac.TypeJobTemplate:          "job_templates",
}

// kind 是指派的對象（使用者或團隊）不同的部分。
type kind struct {
	field      string // user 或 team
	title      string
	targetHelp string
	schema     *query.Schema
	list       func(ctx context.Context, q *query.Query, limit, offset int) ([]assignment, error)
	count      func(ctx context.Context, q *query.Query) (int64, error)
	// summaries 查詢對象的摘要。
	summaries func(ctx context.Context, ids []int64) (map[int64]any, error)
	// visible 回傳對象是否存在且看得到（DAB 的 visible_users、visible_teams）。
	visible func(ctx context.Context, id int64) (bool, error)
	// set 指派或撤銷，回傳指派的 id。
	set func(ctx context.Context, targetID int64, g identityapi.Grant, on bool) (int64, error)
	// render 組成完整的表示。
	render func(c *resource.Context, a assignment, j assignmentJSON) any

	// 以下給 role_user_access、role_team_access 使用（access.go）。
	// accessSchema 不含 role_assignments，給 OPTIONS 與存在的檢查；列表用 accessSchemaOf。
	accessSchema *query.Schema
	// accessSchemaOf 是一個物件的存取列表的 Schema（多了只走到授予權限的指派的 role_assignments）。
	accessSchemaOf func(rbac.Access) *query.Schema
	grantSchema    *query.Schema // 個別對象的指派可以篩選的欄位
	accessFields   []render.Field
	listAccess     func(ctx context.Context, q *query.Query, limit, offset int) ([]accessActor, error)
	countAccess    func(ctx context.Context, q *query.Query) (int64, error)
	// actors 與 grants 是有權限的對象與授予權限的指派的條件。
	actors func(a rbac.Access) query.Cond
	grants func(a rbac.Access) query.Cond
}

func (s *Server) userKind() *kind {
	return &kind{
		field: "user", title: "User", targetHelp: "The user this role is assigned to.",
		schema: rbac.UserAssignmentSchema,
		list: func(ctx context.Context, q *query.Query, limit, offset int) ([]assignment, error) {
			items, err := s.Ops.RBAC.ListUserAssignments(ctx, q, limit, offset)
			out := make([]assignment, len(items))
			for i, a := range items {
				out[i] = assignment{
					id: a.ID, roleID: a.RoleDefinitionID, targetID: a.UserID, contentType: a.ContentType,
					objectID: a.ObjectID, created: a.Created, createdByID: a.CreatedByID,
				}
			}
			return out, err
		},
		count: s.Ops.RBAC.CountUserAssignments,
		summaries: func(ctx context.Context, ids []int64) (map[int64]any, error) {
			users, err := s.Ops.Summaries(ctx, ids)
			return asAny(users), err
		},
		visible: func(ctx context.Context, id int64) (bool, error) {
			c, err := s.Ops.RBAC.VisibleUsers(ctx, identityapi.CurrentUser(ctx))
			if err != nil {
				return false, err
			}
			n, err := s.Ops.Users.CountUsers(ctx, byID(identity.UserSchema, id, c))
			return n > 0, err
		},
		set: s.setUser,
		render: func(c *resource.Context, a assignment, j assignmentJSON) any {
			j.Related.User, j.SummaryFields.User = c.URL("users", a.targetID), a.target
			return userAssignmentJSON{assignmentJSON: j, User: a.targetID}
		},
		accessSchema: rbac.AccessUserSchema, accessSchemaOf: rbac.Access.UserSchema, grantSchema: rbac.AccessUserAssignmentSchema, accessFields: userAccessFields(),
		listAccess: s.listUserAccess, countAccess: s.Ops.RBAC.CountAccessUsers,
		actors: rbac.Access.Users, grants: rbac.Access.UserAssignments,
	}
}

func (s *Server) teamKind() *kind {
	return &kind{
		field: "team", title: "Team", targetHelp: "The team that receives permissions.",
		schema: rbac.TeamAssignmentSchema,
		list: func(ctx context.Context, q *query.Query, limit, offset int) ([]assignment, error) {
			items, err := s.Ops.RBAC.ListTeamAssignments(ctx, q, limit, offset)
			out := make([]assignment, len(items))
			for i, a := range items {
				out[i] = assignment{
					id: a.ID, roleID: a.RoleDefinitionID, targetID: a.TeamID, contentType: a.ContentType,
					objectID: a.ObjectID, created: a.Created, createdByID: a.CreatedByID,
				}
			}
			return out, err
		},
		count: s.Ops.RBAC.CountTeamAssignments,
		summaries: func(ctx context.Context, ids []int64) (map[int64]any, error) {
			teams, err := s.Ops.RBAC.ObjectSummaries(ctx, rbac.TypeTeam, ids)
			out := make(map[int64]any, len(teams))
			for id, t := range teams {
				out[id] = s.summary(t)
			}
			return out, err
		},
		visible: func(ctx context.Context, id int64) (bool, error) {
			c, err := s.Ops.RBAC.VisibleTeams(ctx, identityapi.CurrentUser(ctx))
			if err != nil {
				return false, err
			}
			n, err := s.Ops.Users.CountTeams(ctx, byID(identity.TeamSchema, id, c))
			return n > 0, err
		},
		set: s.setTeam,
		render: func(c *resource.Context, a assignment, j assignmentJSON) any {
			j.Related.Team, j.SummaryFields.Team = c.URL("teams", a.targetID), a.target
			return teamAssignmentJSON{assignmentJSON: j, Team: a.targetID}
		},
		accessSchema: rbac.AccessTeamSchema, accessSchemaOf: rbac.Access.TeamSchema, grantSchema: rbac.AccessTeamAssignmentSchema, accessFields: teamAccessFields(),
		listAccess: s.listTeamAccess, countAccess: s.Ops.RBAC.CountAccessTeams,
		actors: rbac.Access.Teams, grants: rbac.Access.TeamAssignments,
	}
}

func asAny[T any](m map[int64]T) map[int64]any {
	out := make(map[int64]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// byID 是「id 相同且符合 visible」的查詢；visible 為 nil 時沒有限制。
func byID(schema *query.Schema, id int64, visible query.Cond) *query.Query {
	q := query.New(schema)
	q.And(schema.Eq("id", id))
	if visible != nil {
		q.And(visible)
	}
	return q
}

func (k *kind) fields() []render.Field {
	return []render.Field{
		readOnly("id", "integer", "ID", ""),
		readOnly("url", "field", "Url", ""),
		readOnly("related", "field", "Related", ""),
		readOnly("summary_fields", "field", "Summary fields", ""),
		readOnly("created", "datetime", "Created", "The date/time this resource was created."),
		readOnly("created_by", "field", "Created by", "The user who created this resource."),
		readOnly("content_type", "field", "Content type", ""),
		field("object_id", render.FieldInfo{
			Type: "string", Label: "Object id",
			HelpText: "The primary key of the object this assignment applies to; null value indicates system-wide assignment.",
		}),
		field("object_ansible_id", render.FieldInfo{
			Type: "string", Label: "Object ansible id",
			HelpText: "The resource id of the object this role applies to. An alternative to the object_id field.",
		}),
		field("role_definition", render.FieldInfo{
			Type: "field", Required: true, Label: "Role definition",
			HelpText: "The role definition which defines permissions conveyed by this assignment.",
		}),
		field(k.field, render.FieldInfo{Type: "field", Label: k.title, HelpText: k.targetHelp}),
		field(k.field+"_ansible_id", render.FieldInfo{Type: "string", Label: k.title + " ansible id"}),
	}
}

// assignments 是 role_user_assignments/ 與 role_team_assignments/。指派建立後不能修改（沒有 PUT、PATCH）。
func (s *Server) assignments(k *kind) *resource.Resource[assignment] {
	res := &resource.Resource[assignment]{
		ListName:   "Role " + k.title + " Assignment List",
		DetailName: "Role " + k.title + " Assignment Detail",
		Path:       "role_" + k.field + "_assignments",
		Schema:     k.schema,
		Fields:     k.fields(),
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]assignment, error) {
			items, err := k.list(ctx, q, limit, offset)
			if err != nil {
				return nil, err
			}
			return items, s.summarize(ctx, k, items)
		},
		Count:      k.count,
		CheckQuery: checkAssignmentQuery,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.Ops.RBAC.VisibleAssignments(ctx, identityapi.CurrentUser(ctx))
		},
		ID:     func(a assignment) int64 { return a.id },
		Render: func(c *resource.Context, a assignment) any { return renderAssignment(c, k, a) },
		// DAB 的權限類別是 IsAuthenticated：OPTIONS 一律列出 POST，能不能指派依請求的內容決定。
		Delete: func(ctx context.Context, a assignment) error { return s.unassign(ctx, k, a) },
	}
	res.Create = func(ctx context.Context, p *resource.Payload) (assignment, error) {
		id, err := s.assign(ctx, k, p)
		if err != nil {
			return assignment{}, err
		}
		return reload(ctx, res, id)
	}
	return res
}

// checkAssignmentQuery 拒絕 DAB 以 ansible_id 篩選指派的參數。query 把它們當作保留的名稱而略過，
// 但默默忽略會回傳全部的指派：collection 以第一筆當作找到的指派，state: absent 就會刪除別人的指派
// （ADR 0030）。空字串視為沒有，同 DAB。
func checkAssignmentQuery(v url.Values) error {
	for _, name := range []string{"user_ansible_id", "team_ansible_id", "object_ansible_id", "assignment"} {
		if slices.ContainsFunc(v[name], func(s string) bool { return s != "" }) {
			return &resource.BadRequestError{Detail: name + ": " + msgNoRegistry}
		}
	}
	return nil
}

// summarize 查詢一頁的指派的關聯物件，每種各一次查詢。
func (s *Server) summarize(ctx context.Context, k *kind, items []assignment) error {
	var roleIDs, targetIDs, userIDs []int64
	objectIDs := map[string][]int64{}
	for _, a := range items {
		roleIDs, targetIDs = append(roleIDs, a.roleID), append(targetIDs, a.targetID)
		if a.createdByID != nil {
			userIDs = append(userIDs, *a.createdByID)
		}
		if a.contentType != nil && a.objectID != nil {
			objectIDs[*a.contentType] = append(objectIDs[*a.contentType], *a.objectID)
		}
	}
	if len(items) == 0 {
		return nil
	}
	roles, err := s.roleSummaries(ctx, roleIDs)
	if err != nil {
		return err
	}
	targets, err := k.summaries(ctx, targetIDs)
	if err != nil {
		return err
	}
	users, err := s.Ops.Summaries(ctx, userIDs)
	if err != nil {
		return err
	}
	objects := map[string]map[int64]rbac.ObjectSummary{}
	for ct, ids := range objectIDs {
		if objects[ct], err = s.Ops.RBAC.ObjectSummaries(ctx, ct, ids); err != nil {
			return err
		}
	}
	for i := range items {
		a := &items[i]
		a.role, a.target = roles[a.roleID], targets[a.targetID]
		if a.createdByID != nil {
			a.createdBy = users[*a.createdByID]
		}
		if a.contentType != nil && a.objectID != nil {
			if o, ok := objects[*a.contentType][*a.objectID]; ok {
				a.object = s.summary(o)
			}
		}
	}
	return nil
}

// roleSummaries 以 id 查詢角色的摘要。
func (s *Server) roleSummaries(ctx context.Context, ids []int64) (map[int64]*roleSummary, error) {
	q := query.New(rbac.RoleDefinitionSchema)
	q.And(identityapi.IDIn(ids))
	rds, err := s.Ops.RBAC.ListRoleDefinitions(ctx, q, -1, 0)
	if err != nil {
		return nil, err
	}
	roles := make(map[int64]*roleSummary, len(rds))
	for _, rd := range rds {
		roles[rd.ID] = &roleSummary{ID: rd.ID, Name: rd.Name, Description: rd.Description, Managed: rd.Managed}
	}
	return roles, nil
}

func renderAssignment(c *resource.Context, k *kind, a assignment) any {
	j := assignmentJSON{
		ID: a.id, URL: c.URL("role_"+k.field+"_assignments", a.id),
		Related: assignmentRelated{
			CreatedBy:      optionalURL(c, "users", a.createdByID),
			RoleDefinition: c.URL("role_definitions", a.roleID),
		},
		SummaryFields: assignmentSummary{CreatedBy: a.createdBy, RoleDefinition: a.role, ContentObject: a.object},
		Created:       a.created, CreatedBy: a.createdByID,
		ContentType: contentTypeSlug(a.contentType), RoleDefinition: a.roleID,
	}
	if a.contentType != nil && a.objectID != nil {
		j.ObjectID = new(strconv.FormatInt(*a.objectID, 10))
		if path, ok := objectPaths[*a.contentType]; ok {
			j.Related.ContentObject = identityapi.ObjectURL(c, path, *a.objectID)
		}
	}
	return k.render(c, a, j)
}

const (
	msgNoRegistry     = "Django-ansible-base resource registry must be installed to use ansible_id fields"
	msgSystemRole     = "System role does not allow for object assignment"
	msgObjectRequired = "Object must be specified for this role assignment"
)

// assign 處理 POST：依 DAB 的順序先驗證欄位（400），再檢查權限（403）。回傳指派的 id；已經有相同的
// 指派時是既有的指派。
func (s *Server) assign(ctx context.Context, k *kind, p *resource.Payload) (int64, error) {
	targetID, g, err := s.assignInput(ctx, k, p)
	if err != nil {
		return 0, err
	}
	id, err := k.set(ctx, targetID, g, true)
	if errors.Is(err, core.ErrNotFound) {
		// 對象在讀取之後被刪除：與一開始就不存在時相同。
		p.RefNotFound(k.field, targetID)
		return 0, p.Err()
	}
	if ae, ok := errors.AsType[*rbac.AssigneeError](err); ok {
		return 0, &resource.BadRequestError{Detail: ae.Message}
	}
	if ve, ok := errors.AsType[*core.ValidationError](err); ok && len(ve.Fields) == 0 {
		// 團隊不能擁有的角色：DAB 在 serializer 的驗證之後才檢查，回應只有訊息的陣列。
		return 0, &resource.MessagesError{Messages: ve.NonField}
	}
	return id, err
}

func (s *Server) assignInput(ctx context.Context, k *kind, p *resource.Payload) (targetID int64, g identityapi.Grant, err error) {
	object, _ := p.NullableString("object_id", resource.StringField{AllowBlank: true})
	if id, ok := p.Ref("role_definition", resource.RefField{Required: true}); ok {
		g.Role, err = s.Ops.RBAC.GetRoleDefinition(ctx, *id)
		if errors.Is(err, core.ErrNotFound) {
			p.RefNotFound("role_definition", *id)
		} else if err != nil {
			return 0, g, err
		}
	}
	target, ok := p.Ref(k.field, resource.RefField{AllowNull: true})
	if ok && target != nil {
		visible, err := k.visible(ctx, *target)
		if err != nil {
			return 0, g, err
		}
		if !visible {
			p.RefNotFound(k.field, *target)
		}
	}
	ansibleID := k.field + "_ansible_id"
	for _, name := range []string{"object_ansible_id", ansibleID} {
		if given(p, name) {
			p.AddError(name, msgNoRegistry)
		}
	}
	if err := p.Err(); err != nil {
		return 0, g, err
	}
	if target == nil {
		msg := fmt.Sprintf("Provide exactly one of %s or %s", k.field, ansibleID)
		p.AddError(k.field, msg)
		p.AddError(ansibleID, msg)
		return 0, g, p.Err()
	}
	g.ObjectID, err = s.objectInput(ctx, g.Role, object)
	return *target, g, err
}

// given 回傳欄位是否有值；null 視為沒有。
func given(p *resource.Payload, name string) bool {
	raw, ok := p.Raw(name)
	return ok && string(raw) != "null"
}

// objectInput 解析指派的物件：要符合角色的資源類型、存在，而且使用者看得到。看不到與不存在相同。
func (s *Server) objectInput(ctx context.Context, rd rbac.RoleDefinition, object *string) (*int64, error) {
	given := object != nil && *object != ""
	switch {
	case rd.ContentType == nil && given:
		return nil, resource.FieldError("object_id", msgSystemRole)
	case rd.ContentType == nil:
		return nil, nil
	case !given:
		return nil, resource.FieldError("object_id", msgObjectRequired)
	}
	id, err := strconv.ParseInt(*object, 10, 64)
	if err != nil {
		return nil, resource.FieldError("object_id", "Incorrect type. Expected pk value, received str.")
	}
	ok, err := s.Ops.RBAC.CanViewObject(ctx, identityapi.CurrentUser(ctx), rbac.Object{Type: *rd.ContentType, ID: id})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, resource.FieldError("object_id", fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id))
	}
	return &id, nil
}

func (s *Server) unassign(ctx context.Context, k *kind, a assignment) error {
	rd, err := s.Ops.RBAC.GetRoleDefinition(ctx, a.roleID)
	if err != nil {
		return err // 角色在讀取之後被刪除時，指派也一併刪除：404
	}
	_, err = k.set(ctx, a.targetID, identityapi.Grant{Role: rd, ObjectID: a.objectID}, false)
	return identityapi.ParentGone(err) // 物件被刪除時同上
}

func (s *Server) setUser(ctx context.Context, targetID int64, g identityapi.Grant, on bool) (int64, error) {
	rb, err := s.Ops.RBAC.PinSettings(ctx)
	if err != nil {
		return 0, err
	}
	a, err := s.Ops.SetGrant(ctx, rb, targetID, g, on, g.Check(on, resource.ErrPermissionDenied))
	return a.ID, err
}

func (s *Server) setTeam(ctx context.Context, targetID int64, g identityapi.Grant, on bool) (int64, error) {
	rb, err := s.Ops.RBAC.PinSettings(ctx)
	if err != nil {
		return 0, err
	}
	a, err := s.Ops.SetTeamGrant(ctx, rb, targetID, g, on, func(ctx context.Context, rb *rbac.Service, actor identity.User) error {
		if !on {
			return allowed(rb.CanUnassignTeam(ctx, actor, targetID, g.Role, g.ObjectID))
		}
		if err := allowed(rb.CanManageAssignment(ctx, actor, g.Role, g.ObjectID)); err != nil {
			return err
		}
		return rb.CheckTeamAssignee(ctx, targetID, g.Role, g.ObjectID)
	})
	return a.ID, err
}
