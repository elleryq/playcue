package rbac

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/elleryq/playcue/internal/query"
)

// AccessUserSchema 與 AccessTeamSchema 是「誰能存取物件」的列表可以篩選的欄位。列表包含請求者看不到的
// 使用者與團隊，所以只有列表中輸出的欄位，不能用來探測其他欄位（例如 email，ADR 0031）。
var (
	AccessUserSchema = &query.Schema{
		Model: "User", Type: "user", Table: "users {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "username", Column: "{t}.username", Type: query.String},
			{Name: "is_superuser", Column: "{t}.is_superuser", Type: query.Bool},
			{Name: "first_name", Column: "{t}.first_name", Type: query.String},
			{Name: "last_name", Column: "{t}.last_name", Type: query.String},
		},
		Search: []string{"username", "first_name", "last_name"},
		Order:  []string{"username"},
	}
	AccessTeamSchema = &query.Schema{
		Model: "Team", Type: "team", Table: "teams {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "organization", Column: "{t}.organization_id", Type: query.Int},
		},
		Search: []string{"name"},
		Order:  []string{"name", "id"},
	}
)

// AccessUserAssignmentSchema 與 AccessTeamAssignmentSchema 是授予權限的指派的列表可以篩選的欄位。指派的
// 對象同樣可能是請求者看不到的，所以沒有走到使用者、團隊與角色的關聯（例如 user__email），只能比對 id。
var (
	AccessUserAssignmentSchema = accessAssignmentSchema("RoleUserAssignment", "role_user_assignments", "user")
	AccessTeamAssignmentSchema = accessAssignmentSchema("RoleTeamAssignment", "role_team_assignments", "team")
)

func accessAssignmentSchema(model, table, actor string) *query.Schema {
	return &query.Schema{
		Model: model, Type: strings.ToLower(model), Table: table + " {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "role_definition", Column: "{t}.role_definition_id", Type: query.Int},
			{Name: actor, Column: "{t}." + actor + "_id", Type: query.Int},
			contentTypeField(),
			{Name: "object_id", Column: "{t}.object_id", Type: query.Int},
			{Name: "created", Column: "{t}.created", Type: query.Time},
			{Name: "created_by", Column: "{t}.created_by_id", Type: query.Int},
		},
		Order: []string{"id"},
	}
}

// accessRoleSchema 是存取列表經過 role_assignments 走到的角色：只有 id 與 name，兩者都在輸出的
// object_role_assignments 中。
var accessRoleSchema = &query.Schema{
	Model: "RoleDefinition", Type: "roledefinition", Table: "role_definitions {t}",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}.name", Type: query.String},
	},
}

// accessRoleAssignmentSchema 是存取列表經過 role_assignments 走到的指派，只能再走到角色。
func accessRoleAssignmentSchema(model, table string) *query.Schema {
	return &query.Schema{
		Model: model, Type: strings.ToLower(model), Table: table + " {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{
				Name: "role_definition", Column: "{t}.role_definition_id", Type: query.Ref,
				Relation: &query.Relation{Schema: accessRoleSchema, From: "role_definitions {r}", Where: "{r}.id = {t}.role_definition_id"},
			},
		},
	}
}

var (
	accessUserRoleAssignmentSchema = accessRoleAssignmentSchema("RoleUserAssignment", "role_user_assignments")
	accessTeamRoleAssignmentSchema = accessRoleAssignmentSchema("RoleTeamAssignment", "role_team_assignments")
)

// UserSchema 是 a 的使用者存取列表的 Schema：AccessUserSchema 加上 role_assignments（例如
// role_assignments__role_definition__name__icontains，ansible-ui 的存取列表使用）。DAB 走到使用者所有的
// 指派；列表包含請求者看不到的使用者，這裡只走到授予 a 權限的指派，它們的角色本來就在輸出中（ADR 0039）。
func (a Access) UserSchema() *query.Schema {
	return withRoleAssignments(AccessUserSchema, accessUserRoleAssignmentSchema, "role_user_assignments", "user", a.userGrants(literal, "{r}"))
}

// TeamSchema 是 a 的團隊存取列表的 Schema，規則同 UserSchema。
func (a Access) TeamSchema() *query.Schema {
	return withRoleAssignments(AccessTeamSchema, accessTeamRoleAssignmentSchema, "role_team_assignments", "team", a.grants(literal, "{r}"))
}

// roleAssignments 是存取列表走到指派的欄位名稱（DAB 的 related_name）。
const roleAssignments = "role_assignments"

// withRoleAssignments 回傳 base 加上 role_assignments 的 Schema，只走到符合 grants 之一的指派。grants 以
// literal 產生，a 要來自 ParseAccessSlug 與存在的物件 id（permission 是 registry 中的名稱）。
func withRoleAssignments(base, rel *query.Schema, table, actor string, grants []string) *query.Schema {
	s := *base
	s.Fields = append(slices.Clip(base.Fields), query.Field{
		Name: roleAssignments,
		Relation: &query.Relation{
			Schema: rel,
			From:   table + " {r}",
			Where:  "{r}." + actor + "_id = {t}.id AND " + anyOf(grants),
		},
	})
	return &s
}

// literal 把值直接寫進 SQL，給沒有參數的 Relation.Where 使用。值只有物件的 id 與 registry 中的 permission
// 名稱，不是請求中的字串。
func literal(v any) string {
	switch v := v.(type) {
	case int64:
		return strconv.FormatInt(v, 10)
	case []string:
		quoted := make([]string, len(v))
		for i, s := range v {
			if strings.ContainsAny(s, `'\`) {
				panic(fmt.Sprintf("rbac: cannot write %q as a literal", s))
			}
			quoted[i] = quote(s)
		}
		return "ARRAY[" + strings.Join(quoted, ", ") + "]"
	default:
		panic(fmt.Sprintf("rbac: cannot write %T as a literal", v))
	}
}

// AccessUser 是能存取物件的使用者。
type AccessUser struct {
	ID          int64  `db:"id"`
	Username    string `db:"username"`
	IsSuperuser bool   `db:"is_superuser"`
	FirstName   string `db:"first_name"`
	LastName    string `db:"last_name"`
}

// AccessTeam 是能存取物件的團隊。
type AccessTeam struct {
	ID             int64  `db:"id"`
	Name           string `db:"name"`
	OrganizationID int64  `db:"organization_id"`
}

// ListAccessUsers 回傳符合查詢（以 AccessUserSchema 或 Access.UserSchema 組成）的一頁使用者。
func (s *Service) ListAccessUsers(ctx context.Context, q *query.Query, limit, offset int) ([]AccessUser, error) {
	return list[AccessUser](ctx, s.conn, AccessUserSchema, q, "{t}.id, {t}.username, {t}.is_superuser, {t}.first_name, {t}.last_name", limit, offset)
}

// CountAccessUsers 回傳符合查詢的使用者數。
func (s *Service) CountAccessUsers(ctx context.Context, q *query.Query) (int64, error) {
	return count(ctx, s.conn, AccessUserSchema, q)
}

// ListAccessTeams 回傳符合查詢（以 AccessTeamSchema 或 Access.TeamSchema 組成）的一頁團隊。
func (s *Service) ListAccessTeams(ctx context.Context, q *query.Query, limit, offset int) ([]AccessTeam, error) {
	return list[AccessTeam](ctx, s.conn, AccessTeamSchema, q, "{t}.id, {t}.name, {t}.organization_id", limit, offset)
}

// CountAccessTeams 回傳符合查詢的團隊數。
func (s *Service) CountAccessTeams(ctx context.Context, q *query.Query) (int64, error) {
	return count(ctx, s.conn, AccessTeamSchema, q)
}

// Access 描述對一個物件的存取，用來反過來查詢誰有權限、經由哪些指派（DAB 的 role_user_access 等）。
// 判斷的規則與 Has 相同。
type Access struct {
	Object Object
	// Permission 是要查詢的 permission；空字串表示物件的類型的任何 permission。
	Permission string
}

// ParseAccessSlug 解析資源類型或 permission 的 slug（shared.team、shared.view_team），回傳資源類型與
// permission（資源類型的 slug 為空字串）。add permission 的對象不是這個類型的物件，不支援。
func ParseAccessSlug(slug string) (contentType, perm string, ok bool) {
	if perm, ok := ParsePermissionSlug(slug); ok && !isAdd(perm) {
		return permissionType(perm).name, perm, true
	}
	contentType, ok = ParseContentTypeSlug(slug)
	return contentType, "", ok
}

func (a Access) permissions() []string {
	if a.Permission != "" {
		return []string{a.Permission}
	}
	return slices.DeleteFunc(Permissions(a.Object.Type), isAdd)
}

// roleHas 是指派 x 的角色包含 perms 之一的條件。
func roleHas(arg argFunc, x string, perms []string) string {
	return "EXISTS (SELECT 1 FROM role_definition_permissions p WHERE p.role_definition_id = " + x +
		".role_definition_id AND p.permission = ANY (" + arg(perms) + "::text[]))"
}

// grants 是指派 x 本身授予權限的條件，符合其中之一即可：角色包含要查詢的 permission，而且指派是全域的、
// 在物件上或在物件的父物件上。
func (a Access) grants(arg argFunc, x string) []string {
	t, id := types[a.Object.Type], arg(a.Object.ID)
	on := []string{
		x + ".content_type IS NULL",
		x + ".content_type = " + quote(t.name) + " AND " + x + ".object_id = " + id,
	}
	if t.parent != "" {
		on = append(on, x+".content_type = "+quote(t.parent)+" AND "+x+".object_id = (SELECT o."+t.parentColumn+
			" FROM "+t.table+" o WHERE o.id = "+id+")")
	}
	has := roleHas(arg, x, a.permissions())
	for i := range on {
		on[i] += " AND " + has
	}
	return on
}

// teams 回傳有權限的團隊的 id。
func (a Access) teams(arg argFunc) string {
	return unionAll("SELECT ta.team_id FROM role_team_assignments ta", a.grants(arg, "ta"))
}

// userGrants 是使用者的指派 x 授予權限的條件，符合其中之一即可：本身授予，或讓使用者成為有權限的團隊的
// 成員（與 memberTeamsSQL 相同：含 member_team 的角色，在團隊上或在團隊的父物件上）。
func (a Access) userGrants(arg argFunc, x string) []string {
	team, member := types[TypeTeam], roleHas(arg, x, []string{MemberTeam})
	return append(a.grants(arg, x),
		x+".content_type = "+quote(team.name)+" AND "+x+".object_id IN ("+a.teams(arg)+") AND "+member,
		x+".content_type = "+quote(team.parent)+" AND "+x+".object_id IN (SELECT m."+team.parentColumn+
			" FROM "+team.table+" m WHERE m.id IN ("+a.teams(arg)+")) AND "+member,
	)
}

// unionAll 對每個條件各查詢一次再合併，可能有重複的列。條件寫在同一個 OR 中時，PostgreSQL 不使用
// (content_type, object_id) 的索引，每次都要掃描所有的指派。
func unionAll(sel string, conds []string) string {
	return sel + " WHERE " + strings.Join(conds, " UNION ALL "+sel+" WHERE ")
}

// anyOf 是符合 conds 之一的條件。
func anyOf(conds []string) string { return "((" + strings.Join(conds, ") OR (") + "))" }

// Users 是有權限的使用者的條件，加在 AccessUserSchema 的查詢上。superuser 一律有權限。
func (a Access) Users() query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		return t + ".is_superuser OR " + t + ".id IN (" + unionAll("SELECT ua.user_id FROM role_user_assignments ua", a.userGrants(arg, "ua")) + ")"
	})
}

// Teams 是有權限的團隊的條件，加在 AccessTeamSchema 的查詢上。
func (a Access) Teams() query.Cond {
	return query.SQL(func(arg func(any) string, t string) string { return t + ".id IN (" + a.teams(arg) + ")" })
}

// UserAssignments 是授予權限的使用者指派的條件，加在 UserAssignmentSchema 或
// AccessUserAssignmentSchema 的查詢上；superuser 沒有對應的指派。
func (a Access) UserAssignments() query.Cond {
	return query.SQL(func(arg func(any) string, t string) string { return anyOf(a.userGrants(arg, t)) })
}

// TeamAssignments 是授予權限的團隊指派的條件，加在 TeamAssignmentSchema 或
// AccessTeamAssignmentSchema 的查詢上。
func (a Access) TeamAssignments() query.Cond {
	return query.SQL(func(arg func(any) string, t string) string { return anyOf(a.grants(arg, t)) })
}

// 指派授予權限的方式（DAB 的 object_role_assignments.type）。
const (
	AccessGlobal   = "global"   // 全域指派
	AccessTeamRole = "team"     // 團隊上的指派，通常是團隊的成員
	AccessDirect   = "direct"   // 物件上的指派
	AccessIndirect = "indirect" // 其他物件上的指派，例如父物件
)

// AssignmentType 回傳在 contentType 的物件 objectID 上的指派（全域時都是 nil）授予權限的方式，順序同
// DAB。DAB 把與物件同類型的指派都當作 direct；其他組織的管理者經由組織的團隊取得權限時，指派不在這個
// 物件上，這裡是 indirect（ADR 0031）。
func (a Access) AssignmentType(contentType *string, objectID *int64) string {
	switch {
	case contentType == nil || objectID == nil:
		return AccessGlobal
	case *contentType == TypeTeam:
		return AccessTeamRole
	case *contentType == a.Object.Type && *objectID == a.Object.ID:
		return AccessDirect
	default:
		return AccessIndirect
	}
}
