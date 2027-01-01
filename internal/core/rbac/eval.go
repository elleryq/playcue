package rbac

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
)

// 權限在查詢時以 SQL 計算（ADR 0025）：
//
//   - 有效的指派：使用者自己的指派，加上所屬團隊的指派。
//   - 所屬的團隊：有含 member_team 的指派，在該團隊上或在它的父物件上。
//     團隊不能擁有團隊角色（ADR 0025），成員關係只有一層。
//   - u 對物件 o 有 permission p：u 是 superuser，或有一個有效指派的角色包含 p，
//     且指派是全域、在 o 上，或在 o 的父物件上。
//
// SQL 中的資源類型與資料表名稱都來自 registry，使用者的輸入一律是參數。

// argFunc 加入一個參數並回傳佔位符，與 query.SQL 的 arg 相同。
type argFunc = func(any) string

// args 收集直接執行的查詢的參數。
type args []any

func (a *args) arg(v any) string {
	*a = append(*a, v)
	return "$" + strconv.Itoa(len(*a))
}

func quote(s string) string { return "'" + s + "'" }

// memberTeamsSQL 回傳使用者 u（佔位符）所屬團隊的 id。
func memberTeamsSQL(u string) string {
	team := types[TypeTeam]
	member := quote(MemberTeam)
	return "SELECT m.object_id FROM role_user_assignments m " +
		"JOIN role_definition_permissions mp ON mp.role_definition_id = m.role_definition_id AND mp.permission = " + member +
		" WHERE m.user_id = " + u + " AND m.content_type = " + quote(team.name) +
		" UNION SELECT x.id FROM " + team.table + " x JOIN role_user_assignments m ON m.content_type = " + quote(team.parent) +
		" AND m.object_id = x." + team.parentColumn +
		" JOIN role_definition_permissions mp ON mp.role_definition_id = m.role_definition_id AND mp.permission = " + member +
		" WHERE m.user_id = " + u
}

// effectiveSQL 回傳使用者的有效指派（role_definition_id、content_type、object_id）。
func effectiveSQL(arg argFunc, userID int64) string {
	u := arg(userID)
	return "SELECT a.role_definition_id, a.content_type, a.object_id FROM role_user_assignments a WHERE a.user_id = " + u +
		" UNION ALL SELECT ta.role_definition_id, ta.content_type, ta.object_id FROM role_team_assignments ta" +
		" WHERE ta.team_id IN (" + memberTeamsSQL(u) + ")"
}

// grantsSQL 回傳授予 perm 的有效指派中，資源類型為 contentType 的物件 id。
func grantsSQL(arg argFunc, userID int64, perm, contentType string) string {
	return "SELECT e.object_id FROM (" + effectiveSQL(arg, userID) + ") e " +
		"JOIN role_definition_permissions p ON p.role_definition_id = e.role_definition_id AND p.permission = " + arg(perm) +
		" WHERE e.content_type = " + quote(contentType)
}

// accessibleIDsSQL 回傳使用者有 perm 的物件（perm 所屬的資源類型）的 id，不含全域指派
// 與 superuser（呼叫端先判斷）。perm 不可是 add permission。
func accessibleIDsSQL(arg argFunc, userID int64, perm string) string {
	t := permissionType(perm)
	sql := grantsSQL(arg, userID, perm, t.name)
	if t.parent != "" {
		sql += " UNION SELECT x.id FROM " + t.table + " x WHERE x." + t.parentColumn +
			" IN (" + grantsSQL(arg, userID, perm, t.parent) + ")"
	}
	return sql
}

// viewableSQL 回傳使用者看得到的 t 類型的物件的 id，不含全域指派與 superuser（呼叫端先判斷）。沒有 view
// permission 的類型看父物件；global 表示包含沒有父物件的（所有人都看得到）。
func viewableSQL(arg argFunc, userID int64, t *resourceType, global bool) string {
	if t.hasView() {
		return accessibleIDsSQL(arg, userID, t.viewPermission())
	}
	sql := "SELECT x.id FROM " + t.table + " x WHERE x." + t.parentColumn +
		" IN (" + accessibleIDsSQL(arg, userID, t.viewPermission()) + ")"
	if global {
		sql += " OR x." + t.parentColumn + " IS NULL"
	}
	return sql
}

// mustPermission 回傳 perm 所屬的資源類型；不是已知的 permission 是程式錯誤。
func mustPermission(perm string) *resourceType {
	t := permissionType(perm)
	if t == nil {
		panic("rbac: unknown permission " + perm)
	}
	return t
}

func (s *Service) exists(ctx context.Context, build func(arg argFunc) string) (bool, error) {
	var a args
	sql := "SELECT EXISTS (" + build(a.arg) + ")"
	var ok bool
	err := s.conn.QueryRow(ctx, sql, a...).Scan(&ok)
	return ok, err
}

// HasGlobal 回傳使用者是否在全域擁有 perm：superuser，或有全域指派的角色包含 perm。
func (s *Service) HasGlobal(ctx context.Context, u identity.User, perm string) (bool, error) {
	mustPermission(perm)
	if u.IsSuperuser {
		return true, nil
	}
	return s.exists(ctx, func(arg argFunc) string {
		return "SELECT 1 FROM (" + effectiveSQL(arg, u.ID) + ") e " +
			"JOIN role_definition_permissions p ON p.role_definition_id = e.role_definition_id AND p.permission = " + arg(perm) +
			" WHERE e.content_type IS NULL"
	})
}

// HasAnywhere 回傳使用者是否在任何物件上（或全域）擁有 perm，例如 OPTIONS 判斷能不能建立物件。
func (s *Service) HasAnywhere(ctx context.Context, u identity.User, perm string) (bool, error) {
	mustPermission(perm)
	if u.IsSuperuser {
		return true, nil
	}
	return s.exists(ctx, func(arg argFunc) string {
		return "SELECT 1 FROM (" + effectiveSQL(arg, u.ID) + ") e " +
			"JOIN role_definition_permissions p ON p.role_definition_id = e.role_definition_id AND p.permission = " + arg(perm)
	})
}

// Has 回傳使用者對物件是否有 perm。add_<type> 的對象是父物件（例如 add_team 檢查組織），
// 沒有父資源的類型（add_organization）只看全域，obj 為 nil。
// 物件的類型與 perm 不相符是程式錯誤。
func (s *Service) Has(ctx context.Context, u identity.User, perm string, obj *Object) (bool, error) {
	t := mustPermission(perm)
	if u.IsSuperuser {
		return true, nil
	}
	target, parent := t, (*resourceType)(nil)
	if isAdd(perm) {
		if t.parent == "" {
			return s.HasGlobal(ctx, u, perm)
		}
		target = types[t.parent]
	} else if t.parent != "" {
		parent = types[t.parent]
	}
	if obj == nil || obj.Type != target.name {
		panic(fmt.Sprintf("rbac: %s is checked on %s, got %v", perm, target.name, obj))
	}
	return s.exists(ctx, func(arg argFunc) string {
		id := arg(obj.ID)
		match := "e.content_type IS NULL OR (e.content_type = " + quote(target.name) + " AND e.object_id = " + id + ")"
		if parent != nil {
			match += " OR (e.content_type = " + quote(parent.name) + " AND e.object_id = (SELECT x." + target.parentColumn +
				" FROM " + target.table + " x WHERE x.id = " + id + "))"
		}
		return "SELECT 1 FROM (" + effectiveSQL(arg, u.ID) + ") e " +
			"JOIN role_definition_permissions p ON p.role_definition_id = e.role_definition_id AND p.permission = " + arg(perm) +
			" WHERE " + match
	})
}

// Visible 回傳使用者有 perm 的物件的條件，加在 perm 所屬資源的列表查詢上
// （resource.Resource.Visible）。superuser 與在全域擁有 perm 時回傳 nil（沒有限制）。
func (s *Service) Visible(ctx context.Context, u identity.User, perm string) (query.Cond, error) {
	return s.VisibleThrough(ctx, u, perm, "id")
}

// VisibleThrough 同 Visible，給不是 RBAC 物件、權限來自另一個物件的資源使用（例如 host 的權限來自
// inventory）：column 是資料表中指向該物件的欄位，由程式指定，不可來自請求。
func (s *Service) VisibleThrough(ctx context.Context, u identity.User, perm, column string) (query.Cond, error) {
	if mustPermission(perm); isAdd(perm) {
		panic("rbac: Visible with add permission " + perm)
	}
	all, err := s.HasGlobal(ctx, u, perm)
	if err != nil || all {
		return nil, err
	}
	return query.SQL(func(arg argFunc, t string) string {
		return t + "." + column + " IN (" + accessibleIDsSQL(arg, u.ID, perm) + ")"
	}), nil
}

// VisibleThroughOrParent 同 VisibleThrough，給物件刪除之後仍然保留的資源使用（例如 job template 的 job）：column 是 NULL
// 時，由父物件（組織）層級的 perm 決定。parent 回傳父物件的 id 的 SQL，t 是資料表的別名。
func (s *Service) VisibleThroughOrParent(ctx context.Context, u identity.User, perm, column string, parent func(t string) string) (query.Cond, error) {
	c, err := s.VisibleThrough(ctx, u, perm, column)
	if err != nil || c == nil {
		return nil, err
	}
	return query.Or(c, query.SQL(func(arg argFunc, t string) string {
		return t + "." + column + " IS NULL AND " + parent(t) + " IN (" + grantsSQL(arg, u.ID, perm, mustPermission(perm).parent) + ")"
	})), nil
}

// HasOnParent 回傳使用者是否在全域或父物件 parentID（nil 時只看全域）上有 perm，規則同 VisibleThroughOrParent。
func (s *Service) HasOnParent(ctx context.Context, u identity.User, perm string, parentID *int64) (bool, error) {
	ok, err := s.HasGlobal(ctx, u, perm)
	if err != nil || ok || parentID == nil {
		return ok, err
	}
	return s.exists(ctx, func(arg argFunc) string {
		return "SELECT 1 WHERE " + arg(*parentID) + "::bigint IN (" + grantsSQL(arg, u.ID, perm, mustPermission(perm).parent) + ")"
	})
}

// AccessibleIDs 是 VisibleThroughOrParent 的範圍，以實際的 id 表示，給不經過 query.Query 的查詢使用。
type AccessibleIDs struct {
	All     bool    // 全部都看得到，此時不查詢 Objects 與 Parents
	Objects []int64 // 有權限的物件
	Parents []int64 // 有這個權限的父物件，只用於物件已經刪除的資料
}

// AccessibleIDs 回傳使用者有 perm 的物件與父物件。
func (s *Service) AccessibleIDs(ctx context.Context, u identity.User, perm string) (AccessibleIDs, error) {
	all, err := s.HasGlobal(ctx, u, perm)
	if err != nil || all {
		return AccessibleIDs{All: all}, err
	}
	var a args
	var out AccessibleIDs
	sql := "SELECT ARRAY(" + accessibleIDsSQL(a.arg, u.ID, perm) + "), ARRAY(" + grantsSQL(a.arg, u.ID, perm, mustPermission(perm).parent) + ")"
	err = s.conn.QueryRow(ctx, sql, a...).Scan(&out.Objects, &out.Parents)
	return out, err
}

// Viewable 回傳使用者看得到的 contentType 的物件的條件，與 CanViewObject 的規則相同。看得到全部時回傳 nil。
func (s *Service) Viewable(ctx context.Context, u identity.User, contentType string) (query.Cond, error) {
	t := types[contentType]
	all, err := s.HasGlobal(ctx, u, t.viewPermission())
	if err != nil || all {
		return nil, err
	}
	return query.SQL(func(arg argFunc, tbl string) string {
		return tbl + ".id IN (" + viewableSQL(arg, u.ID, t, true) + ")"
	}), nil
}

// AccessibleTo 是 u 有 perm 的物件的條件，包括經由全域角色。與 Visible 的範圍相同，但不查詢資料庫，
// 給範圍由路徑中的使用者決定的列表使用（例如 users/<id>/credentials/）。
func AccessibleTo(u identity.User, perm string) query.Cond {
	if mustPermission(perm); isAdd(perm) {
		panic("rbac: AccessibleTo with add permission " + perm)
	}
	return query.SQL(func(arg argFunc, t string) string {
		if u.IsSuperuser {
			return "TRUE"
		}
		return t + ".id IN (" + accessibleIDsSQL(arg, u.ID, perm) + ") OR EXISTS (SELECT 1 FROM (" + effectiveSQL(arg, u.ID) + ") e " +
			"JOIN role_definition_permissions p ON p.role_definition_id = e.role_definition_id AND p.permission = " + arg(perm) +
			" WHERE e.content_type IS NULL)"
	})
}

// hasGlobalRole 回傳使用者是否有任何全域指派。全域角色只有 view permission（ADR 0025）。
func (s *Service) hasGlobalRole(ctx context.Context, u identity.User) (bool, error) {
	return s.exists(ctx, func(arg argFunc) string {
		return "SELECT 1 FROM role_user_assignments a WHERE a.user_id = " + arg(u.ID) + " AND a.content_type IS NULL"
	})
}

// canViewAllUsers 同 DAB 的 can_view_all_users，另外加上擁有全域角色的使用者（ADR 0025）。
func (s *Service) canViewAllUsers(ctx context.Context, u identity.User) (bool, error) {
	if u.IsSuperuser {
		return true, nil
	}
	if ok, err := s.hasGlobalRole(ctx, u); err != nil || ok {
		return ok, err
	}
	orgAdminsSeeAll, err := s.setting(ctx, orgAdminsCanSeeAllUsers)
	if err != nil || !orgAdminsSeeAll {
		return false, err
	}
	return s.HasAnywhere(ctx, u, ChangeOrganization)
}

// VisibleUsers 回傳使用者看得到的使用者的條件（同 DAB 的 visible_users）：看得到的組織的成員、
// superuser 與自己。看得到所有使用者時回傳 nil。
func (s *Service) VisibleUsers(ctx context.Context, u identity.User) (query.Cond, error) {
	all, err := s.canViewAllUsers(ctx, u)
	if err != nil || all {
		return nil, err
	}
	return query.SQL(func(arg argFunc, t string) string {
		return t + ".id IN (SELECT a.user_id FROM role_user_assignments a " +
			"JOIN role_definition_permissions p ON p.role_definition_id = a.role_definition_id AND p.permission = " + quote(MemberOrganization) +
			" WHERE a.content_type = " + quote(TypeOrganization) +
			" AND a.object_id IN (" + accessibleIDsSQL(arg, u.ID, ViewOrganization) + "))" +
			" OR " + t + ".is_superuser OR " + t + ".id = " + arg(u.ID)
	}), nil
}

// VisibleTeams 回傳使用者看得到的團隊的條件（同 DAB 的 visible_teams）。看得到所有團隊時回傳 nil。
func (s *Service) VisibleTeams(ctx context.Context, u identity.User) (query.Cond, error) {
	all, err := s.canViewAllUsers(ctx, u)
	if err != nil || all {
		return nil, err
	}
	return s.Visible(ctx, u, ViewTeam)
}

// VisibleAssignments 回傳使用者看得到的角色指派的條件，加在 UserAssignmentSchema 或 TeamAssignmentSchema
// 的查詢上（DAB 的 visible_items）：看得到指派所在的物件，就看得到指派；有全域指派的使用者另外看得到
// 所有的全域指派。看得到全部時回傳 nil。所有人都看得到的物件（全域的 execution environment）不能有指派，
// 不算在內。
func (s *Service) VisibleAssignments(ctx context.Context, u identity.User) (query.Cond, error) {
	if u.IsSuperuser {
		return nil, nil
	}
	var conds []query.Cond
	global, err := s.hasGlobalRole(ctx, u)
	if err != nil {
		return nil, err
	}
	if global {
		conds = append(conds, query.SQL(func(_ argFunc, t string) string { return t + ".content_type IS NULL" }))
	}
	for _, name := range typeOrder {
		all, err := s.HasGlobal(ctx, u, types[name].viewPermission())
		if err != nil {
			return nil, err
		}
		conds = append(conds, query.SQL(func(arg argFunc, t string) string {
			c := t + ".content_type = " + quote(name)
			if !all {
				c += " AND " + t + ".object_id IN (" + viewableSQL(arg, u.ID, types[name], false) + ")"
			}
			return c
		}))
	}
	return query.Or(conds...), nil
}

// ObjectSummary 是 RBAC 物件的摘要。
type ObjectSummary struct {
	ID          int64
	Name        string
	Description string
}

// ObjectSummaries 以 id 查詢 contentType 的物件的摘要；不存在的物件不在結果中。
func (s *Service) ObjectSummaries(ctx context.Context, contentType string, ids []int64) (map[int64]ObjectSummary, error) {
	out := map[int64]ObjectSummary{}
	t := types[contentType]
	if t == nil || len(ids) == 0 {
		return out, nil
	}
	rows, err := s.conn.Query(ctx, "SELECT id, name, description FROM "+t.table+" WHERE id = ANY ($1::bigint[])", ids)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ObjectSummary])
	if err != nil {
		return nil, err
	}
	for _, o := range items {
		out[o.ID] = o
	}
	return out, nil
}

// CanViewObject 回傳物件是否存在且使用者看得到它。
func (s *Service) CanViewObject(ctx context.Context, u identity.User, obj Object) (bool, error) {
	if !ValidContentType(obj.Type) {
		return false, nil
	}
	found, err := s.ObjectSummaries(ctx, obj.Type, []int64{obj.ID})
	if err != nil || len(found) == 0 {
		return false, err
	}
	t := types[obj.Type]
	if t.hasView() {
		return s.Has(ctx, u, t.viewPermission(), &obj)
	}
	if ok, err := s.HasGlobal(ctx, u, t.viewPermission()); err != nil || ok {
		return ok, err
	}
	return s.exists(ctx, func(arg argFunc) string {
		return "SELECT 1 WHERE " + arg(obj.ID) + "::bigint IN (" + viewableSQL(arg, u.ID, t, true) + ")"
	})
}

// CanChangeUser 回傳 actor 能不能修改 target 的資料（修改、重設密碼、刪除）：
// superuser 可以；不能修改 superuser；MANAGE_ORGANIZATION_AUTH 為 false 時只有 superuser；
// 可以修改自己；否則 target 至少屬於一個組織，且 actor 的權限涵蓋 target 所有的權限：
//
//   - target 有全域指派（例如 Platform Auditor）時，只有 superuser 能修改。
//   - target 的每個有效指派（自己的與所屬團隊的）所在的物件 o：actor 對 o 有 change_<type>，
//     而且指派的角色中的每個 permission，actor 在 o 上（全域、o 本身或 o 的父物件）也都有。
//
// DAB 的 can_change_user 只檢查 target 所屬的組織，組織管理者能藉由重設密碼取得 target
// 在組織以外的權限；這裡比 DAB 嚴格（ADR 0026、0027）。
func (s *Service) CanChangeUser(ctx context.Context, actor, target identity.User) (bool, error) {
	return s.canChangeUser(ctx, actor, target, true)
}

// CanAdministerUser 同 CanChangeUser，但修改自己不算（DAB 的 can_change_user 以
// can_self_edit=False 呼叫，ALLOW_USER_EMAIL_SELF_EDIT 等為預設的 false）：
// 用於只有管理者能修改的欄位，例如 email 與 username。
func (s *Service) CanAdministerUser(ctx context.Context, actor, target identity.User) (bool, error) {
	return s.canChangeUser(ctx, actor, target, false)
}

func (s *Service) canChangeUser(ctx context.Context, actor, target identity.User, selfEdit bool) (bool, error) {
	switch {
	case actor.IsSuperuser:
		return true, nil
	case target.IsSuperuser:
		return false, nil
	}
	manage, err := s.setting(ctx, manageOrganizationAuth)
	if err != nil || !manage {
		return false, err
	}
	if actor.ID == target.ID && selfEdit {
		return true, nil
	}
	return s.administers(ctx, actor, target)
}

// UserAccess 是 actor 對 target 的 CanChangeUser 與 CanAdministerUser。
type UserAccess struct {
	Change, Administer bool
}

// UserAccess 以最多一次查詢回傳 CanChangeUser 與 CanAdministerUser，給兩者都需要的檢查使用（例如
// 修改使用者的 username、email），避免在鎖住使用者的交易中重複相同的查詢（#48）。needAdminister 為
// false 時，修改自己不查詢（Administer 為 false），與只呼叫 CanChangeUser 相同。
func (s *Service) UserAccess(ctx context.Context, actor, target identity.User, needAdminister bool) (UserAccess, error) {
	switch {
	case actor.IsSuperuser:
		return UserAccess{Change: true, Administer: true}, nil
	case target.IsSuperuser:
		return UserAccess{}, nil
	}
	manage, err := s.setting(ctx, manageOrganizationAuth)
	if err != nil || !manage {
		return UserAccess{}, err
	}
	self := actor.ID == target.ID
	if self && !needAdminister {
		return UserAccess{Change: true}, nil
	}
	admin, err := s.administers(ctx, actor, target)
	if err != nil {
		return UserAccess{}, err
	}
	return UserAccess{Change: admin || self, Administer: admin}, nil
}

// administers 是 canChangeUser 不看 superuser、設定與修改自己時的條件：target 至少屬於一個組織，且
// actor 的權限涵蓋 target 所有的權限。
func (s *Service) administers(ctx context.Context, actor, target identity.User) (bool, error) {
	return s.exists(ctx, func(arg argFunc) string {
		return coversUserSQL(arg, actor.ID, target.ID) + " AND EXISTS (" + accessibleIDsSQL(arg, target.ID, MemberOrganization) + ")"
	})
}

// holdsSQL 回傳 actor 在一個物件上擁有 need.permission 的條件：有一個有效指派的角色包含它，且指派是
// 全域的、在物件本身，或在物件的父物件上。contentType 與 objectID 是物件的 SQL 運算式。
func holdsSQL(arg argFunc, actorID int64, contentType, objectID string) string {
	return heldSQL("("+actorPermissionsSQL(arg, actorID)+")", contentType, objectID)
}

// actorPermissionsSQL 是 actor 的有效指派與其中的 permission（content_type, object_id, permission）。
func actorPermissionsSQL(arg argFunc, actorID int64) string {
	return "SELECT a.content_type, a.object_id, ap.permission FROM (" + effectiveSQL(arg, actorID) + ") a" +
		" JOIN role_definition_permissions ap ON ap.role_definition_id = a.role_definition_id"
}

// heldSQL 同 holdsSQL，actor 的 permission 來自 from（actorPermissionsSQL 的子查詢或 CTE 的名稱）。
func heldSQL(from, contentType, objectID string) string {
	var on strings.Builder
	on.WriteString("a.content_type IS NULL OR (a.content_type = " + contentType + " AND a.object_id = " + objectID + ")")
	for _, name := range typeOrder {
		if t := types[name]; t.parent != "" {
			on.WriteString(" OR (" + contentType + " = " + quote(t.name) + " AND a.content_type = " + quote(t.parent) +
				" AND a.object_id = (SELECT x." + t.parentColumn + " FROM " + t.table + " x WHERE x.id = " + objectID + "))")
		}
	}
	return "EXISTS (SELECT 1 FROM " + from + " a WHERE a.permission = need.permission AND (" + on.String() + "))"
}

// coversUserSQL 是「actor 的權限涵蓋 target 所有的權限」（ADR 0027 第 6 條）時有一列的查詢。
// actor 的有效指派與 permission 先在 materialized CTE 中算好一次，不對 target 的每個 (指派, permission)
// 重新計算（#48）。
func coversUserSQL(arg argFunc, actorID, targetID int64) string {
	// need 是 e 要求 actor 擁有的 permission：角色中的每個 permission，加上 change_<type>。
	// 全域指派的 content_type 為 NULL，由外層的條件拒絕。
	return "WITH actor_perms AS MATERIALIZED (" + actorPermissionsSQL(arg, actorID) + ")" +
		" SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM (" + effectiveSQL(arg, targetID) + ") e" +
		" CROSS JOIN LATERAL (SELECT tp.permission FROM role_definition_permissions tp" +
		" WHERE tp.role_definition_id = e.role_definition_id" +
		" UNION SELECT 'change_' || e.content_type) need" +
		" WHERE e.content_type IS NULL OR NOT " + heldSQL("actor_perms", "e.content_type", "e.object_id") + ")"
}

// PlatformAuditors 回傳 userIDs 中有 Platform Auditor（內建的全域角色）指派的使用者，
// 給 API 的 is_platform_auditor 使用。團隊不能擁有全域角色（ADR 0025），只看使用者自己的指派。
func (s *Service) PlatformAuditors(ctx context.Context, userIDs []int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	if len(userIDs) == 0 {
		return out, nil
	}
	rows, err := s.conn.Query(ctx, "SELECT DISTINCT a.user_id FROM role_user_assignments a "+
		"JOIN role_definitions rd ON rd.id = a.role_definition_id "+
		"WHERE a.content_type IS NULL AND rd.managed AND rd.name = $1 AND a.user_id = ANY ($2::bigint[])",
		PlatformAuditor, userIDs)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// CanManageTeams 回傳設定是否允許使用者建立、修改、刪除團隊：MANAGE_ORGANIZATION_AUTH 為 false 時
// 只有 superuser（AWX 的 TeamAccess）。對個別組織或團隊的 permission 由呼叫端另外檢查。
func (s *Service) CanManageTeams(ctx context.Context, u identity.User) (bool, error) {
	if u.IsSuperuser {
		return true, nil
	}
	return s.setting(ctx, manageOrganizationAuth)
}

// CanAddUser 回傳使用者能不能建立使用者（同 DAB 的 AnsibleBaseUserPermissions）：superuser，
// 或 MANAGE_ORGANIZATION_AUTH 為 true 且是任一組織的管理者（有 change_organization）。
func (s *Service) CanAddUser(ctx context.Context, u identity.User) (bool, error) {
	if u.IsSuperuser {
		return true, nil
	}
	manage, err := s.setting(ctx, manageOrganizationAuth)
	if err != nil || !manage {
		return false, err
	}
	return s.HasAnywhere(ctx, u, ChangeOrganization)
}
