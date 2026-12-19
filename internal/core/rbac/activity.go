package rbac

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
)

// roleDefinitionAudit 是 role definition 記錄在稽核紀錄的欄位，content_type 與 permissions 以 slug 表示。
var roleDefinitionAudit = audit.Define(audit.TypeRoleDefinition, []audit.Field[RoleDefinition]{
	{Name: "name", Get: func(rd RoleDefinition) any { return rd.Name }},
	{Name: "description", Get: func(rd RoleDefinition) any { return rd.Description }},
	{Name: "content_type", Get: func(rd RoleDefinition) any {
		if rd.ContentType == nil {
			return nil
		}
		return ContentTypeSlug(*rd.ContentType)
	}},
	{Name: "permissions", Get: func(rd RoleDefinition) any { return PermissionSlugs(rd.Permissions) }},
})

// recordRoleDefinition 記錄角色的變更。角色不屬於任何組織，只有 superuser 與 Platform Auditor 看得到。
func recordRoleDefinition(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, rd RoleDefinition, changes audit.Changes) error {
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeRoleDefinition, ID: rd.ID, Name: rd.Name}, Changes: changes,
	})
}

// recordAssignment 記錄角色的指派或撤銷：物件是使用者或團隊（assigneeType），關聯物件是角色所在的物件
// obj，全域角色（obj 為 nil）時是角色本身。組織是 obj 所屬的組織，與被指派的使用者或團隊無關。
func recordAssignment(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, assigneeType string, assigneeID int64, rd *RoleDefinition, obj *Object) error {
	e := audit.Entry{
		Operation: op,
		Object:    audit.Object{Type: assigneeType, ID: assigneeID},
		Related:   &audit.Object{Type: audit.TypeRoleDefinition, ID: rd.ID, Name: rd.Name},
		Role:      &audit.Role{ID: rd.ID, Name: rd.Name},
	}
	assignee := "SELECT name FROM teams WHERE id = $1"
	if assigneeType == audit.TypeUser {
		e.Subject = assigneeID
		assignee = "SELECT username FROM users WHERE id = $1"
	}
	if err := tx.QueryRow(ctx, assignee, assigneeID).Scan(&e.Object.Name); err != nil {
		return err
	}
	if obj != nil {
		e.Related = &audit.Object{Type: obj.Type, ID: obj.ID}
		// 不認得的類型（較新版本的 migration 加入）只記下類型與 id。
		if t := types[obj.Type]; t != nil {
			org := "NULL::bigint"
			switch {
			case t.name == TypeOrganization:
				org = "id"
			case t.parent == TypeOrganization:
				org = t.parentColumn
			}
			var orgID *int64
			// table 與欄位名稱來自 registry，不是使用者輸入。
			err := tx.QueryRow(ctx, "SELECT name, "+org+" FROM "+t.table+" WHERE id = $1", obj.ID).Scan(&e.Related.Name, &orgID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if orgID != nil {
				e.Organizations = []int64{*orgID}
			}
		}
	}
	return audit.Record(ctx, tx, actor, e)
}

// VisibleActivity 回傳使用者看得到的稽核紀錄的條件（ADR 0033），加在 audit.Table 的查詢上。superuser 與
// Platform Auditor 看得到全部（回傳 nil）；其他人要符合任一項：
//
//   - 紀錄所屬的使用者是自己。
//   - 對紀錄中的任一個組織有 change_organization。
//   - 對屬於組織的物件（例如團隊）有 view_<type>；指派角色的紀錄看角色所在的物件，不看被指派的對象。
//   - 使用者本身的建立、修改與刪除：對他目前所屬的任一個組織有 change_organization。
func (s *Service) VisibleActivity(ctx context.Context, u identity.User) (query.Cond, error) {
	if u.IsSuperuser {
		return nil, nil
	}
	auditors, err := s.PlatformAuditors(ctx, []int64{u.ID})
	if err != nil || auditors[u.ID] {
		return nil, err
	}
	return query.SQL(func(arg argFunc, t string) string {
		const crud = " IN ('create', 'update', 'delete')"
		managed := accessibleIDsSQL(arg, u.ID, ChangeOrganization)
		var sql strings.Builder
		sql.WriteString(t + ".subject_user_id = " + arg(u.ID) +
			" OR " + t + ".organization_ids && ARRAY(" + managed + ")" +
			" OR (" + t + ".operation" + crud + " AND " + t + ".object_type = " + quote(audit.TypeUser) + " AND " + t + ".object_id IN (" +
			"SELECT a.user_id FROM role_user_assignments a JOIN role_definition_permissions p" +
			" ON p.role_definition_id = a.role_definition_id AND p.permission = " + quote(MemberOrganization) +
			" WHERE a.content_type = " + quote(TypeOrganization) + " AND a.object_id IN (" + managed + ")))")
		for _, name := range typeOrder {
			if types[name].parent == "" {
				continue
			}
			ids := accessibleIDsSQL(arg, u.ID, "view_"+name)
			sql.WriteString(" OR (" + t + ".operation" + crud + " AND " + t + ".object_type = " + quote(name) + " AND " + t + ".object_id IN (" + ids + "))" +
				" OR (" + t + ".related_type = " + quote(name) + " AND " + t + ".related_id IN (" + ids + "))")
		}
		return sql.String()
	}), nil
}
