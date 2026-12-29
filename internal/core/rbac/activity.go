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

// assignmentRecorder 記錄同一個角色在同一個物件上的指派或撤銷：物件是使用者或團隊（assigneeType），關聯
// 物件是角色所在的物件 obj，全域角色（obj 為 nil）時是角色本身。組織是 obj 所屬的組織，與被指派的使用者或
// 團隊無關。
type assignmentRecorder struct {
	tx           pgx.Tx
	actor        *int64
	op           audit.Operation
	assigneeType string
	rd           *RoleDefinition
	obj          *Object
	// entry 是各筆紀錄相同的部分，在第一筆時讀取：這時物件已經鎖住，名稱與組織不會改變。
	entry *audit.Entry
}

func (r *assignmentRecorder) record(ctx context.Context, assigneeID int64) error {
	if r.entry == nil {
		e, err := r.common(ctx)
		if err != nil {
			return err
		}
		r.entry = &e
	}
	e := *r.entry
	e.Object = audit.Object{Type: r.assigneeType, ID: assigneeID}
	assignee := "SELECT name FROM teams WHERE id = $1"
	if r.assigneeType == audit.TypeUser {
		e.Subject = assigneeID
		assignee = "SELECT username FROM users WHERE id = $1"
	}
	if err := r.tx.QueryRow(ctx, assignee, assigneeID).Scan(&e.Object.Name); err != nil {
		return err
	}
	return audit.Record(ctx, r.tx, r.actor, e)
}

func (r *assignmentRecorder) common(ctx context.Context) (audit.Entry, error) {
	rd, obj := r.rd, r.obj
	e := audit.Entry{
		Operation: r.op,
		Related:   &audit.Object{Type: audit.TypeRoleDefinition, ID: rd.ID, Name: rd.Name},
		Role:      &audit.Role{ID: rd.ID, Name: rd.Name},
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
			err := r.tx.QueryRow(ctx, "SELECT name, "+org+" FROM "+t.table+" WHERE id = $1", obj.ID).Scan(&e.Related.Name, &orgID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return e, err
			}
			if orgID != nil {
				e.Organizations = []int64{*orgID}
			}
		}
	}
	return e, nil
}

// VisibleActivity 回傳使用者看得到的稽核紀錄的條件（ADR 0033），加在 audit.Table 的查詢上。superuser 與
// Platform Auditor 看得到全部（回傳 nil）；其他人要符合任一項：
//
//   - 紀錄所屬的使用者是自己。
//   - 對紀錄中的任一個組織有 change_organization。
//   - 看得到屬於組織的物件（例如團隊，有 view_<type>）；全域的 execution environment 不算。指派角色的紀錄看角色所在的物件，不看被指派的對象。
//   - host 與 group 的紀錄：對它們所屬的 inventory 有 view_inventory。
//   - 使用者本身的建立、修改與刪除：對他目前所屬的任一個組織有 change_organization。
func (s *Service) VisibleActivity(ctx context.Context, u identity.User) (query.Cond, error) {
	if u.IsSuperuser {
		return nil, nil
	}
	auditors, err := s.PlatformAuditors(ctx, []int64{u.ID})
	if err != nil || auditors[u.ID] {
		return nil, err
	}
	// 先取出可以存取的 id，再以實際的值查詢紀錄：條件中有子查詢時，planner 不知道符合的紀錄有多少，
	// 常選擇依 id 的順序掃描整個資料表再逐筆過濾，看得到的紀錄很少時很慢（#77）。
	var a args
	managed := accessibleIDsSQL(a.arg, u.ID, ChangeOrganization)
	var sql strings.Builder
	sql.WriteString("SELECT ARRAY(" + managed + "), ARRAY(" +
		"SELECT DISTINCT a.user_id FROM role_user_assignments a JOIN role_definition_permissions p" +
		" ON p.role_definition_id = a.role_definition_id AND p.permission = " + quote(MemberOrganization) +
		" WHERE a.content_type = " + quote(TypeOrganization) + " AND a.object_id IN (" + managed + "))")
	var children []string
	for _, name := range typeOrder {
		if types[name].parent != "" {
			children = append(children, name)
			sql.WriteString(", ARRAY(" + viewableSQL(a.arg, u.ID, types[name], false) + ")")
		}
	}
	var orgs, members []int64
	ids := make([][]int64, len(children))
	dest := []any{&orgs, &members}
	for i := range ids {
		dest = append(dest, &ids[i])
	}
	if err := s.conn.QueryRow(ctx, sql.String(), a...).Scan(dest...); err != nil {
		return nil, err
	}
	return query.SQL(func(arg argFunc, t string) string {
		const crud = " IN ('create', 'update', 'delete')"
		var sql strings.Builder
		sql.WriteString(t + ".subject_user_id = " + arg(u.ID))
		// 沒有 id 的條件不加上去，讓 planner 只考慮用得到的索引。
		if len(orgs) > 0 {
			sql.WriteString(" OR " + t + ".organization_ids && " + arg(orgs) + "::bigint[]")
		}
		if len(members) > 0 {
			sql.WriteString(" OR (" + t + ".operation" + crud + " AND " + t + ".object_type = " + quote(audit.TypeUser) +
				" AND " + t + ".object_id = ANY (" + arg(members) + "::bigint[]))")
		}
		for i, name := range children {
			if len(ids[i]) == 0 {
				continue
			}
			v := arg(ids[i])
			sql.WriteString(" OR (" + t + ".operation" + crud + " AND " + t + ".object_type = " + quote(name) + " AND " + t + ".object_id = ANY (" + v + "::bigint[]))" +
				" OR (" + t + ".related_type = " + quote(name) + " AND " + t + ".related_id = ANY (" + v + "::bigint[]))")
			if name == TypeInventory {
				sql.WriteString(" OR " + t + ".inventory_id = ANY (" + v + "::bigint[])")
			}
		}
		return sql.String()
	}), nil
}
