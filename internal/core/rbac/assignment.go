package rbac

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/db"
)

// UserAssignment 是使用者的角色指派。ContentType 與 ObjectID 為 nil 時是全域指派。
type UserAssignment struct {
	ID               int64     `db:"id"`
	RoleDefinitionID int64     `db:"role_definition_id"`
	UserID           int64     `db:"user_id"`
	ContentType      *string   `db:"content_type"`
	ObjectID         *int64    `db:"object_id"`
	Created          time.Time `db:"created"`
	CreatedByID      *int64    `db:"created_by_id"`
}

// TeamAssignment 是團隊的角色指派。團隊的成員繼承這些角色。
type TeamAssignment struct {
	ID               int64     `db:"id"`
	RoleDefinitionID int64     `db:"role_definition_id"`
	TeamID           int64     `db:"team_id"`
	ContentType      *string   `db:"content_type"`
	ObjectID         *int64    `db:"object_id"`
	Created          time.Time `db:"created"`
	CreatedByID      *int64    `db:"created_by_id"`
}

const (
	userAssignmentColumns = "{t}.id, {t}.role_definition_id, {t}.user_id, {t}.content_type, {t}.object_id, {t}.created, {t}.created_by_id"
	teamAssignmentColumns = "{t}.id, {t}.role_definition_id, {t}.team_id, {t}.content_type, {t}.object_id, {t}.created, {t}.created_by_id"
)

// ListUserAssignments 回傳符合查詢（以 UserAssignmentSchema 或 AccessUserAssignmentSchema 組成）的一頁指派。
func (s *Service) ListUserAssignments(ctx context.Context, q *query.Query, limit, offset int) ([]UserAssignment, error) {
	return list[UserAssignment](ctx, s.conn, either(q, AccessUserAssignmentSchema, UserAssignmentSchema), q, userAssignmentColumns, limit, offset)
}

// CountUserAssignments 回傳符合查詢的指派數。
func (s *Service) CountUserAssignments(ctx context.Context, q *query.Query) (int64, error) {
	return count(ctx, s.conn, either(q, AccessUserAssignmentSchema, UserAssignmentSchema), q)
}

// ListTeamAssignments 回傳符合查詢（以 TeamAssignmentSchema 或 AccessTeamAssignmentSchema 組成）的一頁指派。
func (s *Service) ListTeamAssignments(ctx context.Context, q *query.Query, limit, offset int) ([]TeamAssignment, error) {
	return list[TeamAssignment](ctx, s.conn, either(q, AccessTeamAssignmentSchema, TeamAssignmentSchema), q, teamAssignmentColumns, limit, offset)
}

// CountTeamAssignments 回傳符合查詢的指派數。
func (s *Service) CountTeamAssignments(ctx context.Context, q *query.Query) (int64, error) {
	return count(ctx, s.conn, either(q, AccessTeamAssignmentSchema, TeamAssignmentSchema), q)
}

// either 在 q 以 alt 組成時回傳 alt，否則回傳 schema：兩者是同一個資料表、可以篩選的欄位不同。
func either(q *query.Query, alt, schema *query.Schema) *query.Schema {
	if q.Schema() == alt {
		return alt
	}
	return schema
}

// AssignUser 把角色指派給使用者：objectID 是角色適用的資源類型的物件 id，全域角色為 nil。
// 已經有相同的指派時回傳既有的指派。角色、使用者或物件不存在時回傳驗證錯誤。
func (s *Service) AssignUser(ctx context.Context, actor *int64, roleDefinitionID, userID int64, objectID *int64) (UserAssignment, error) {
	out, err := s.AssignUsers(ctx, actor, roleDefinitionID, []int64{userID}, objectID)
	if err != nil {
		return UserAssignment{}, err
	}
	return out[0], nil
}

// AssignUsers 在一個交易中把同一個角色指派給多個使用者，依序回傳指派；任何一個失敗時全部不變。
// 其他同 AssignUser。
func (s *Service) AssignUsers(ctx context.Context, actor *int64, roleDefinitionID int64, userIDs []int64, objectID *int64) ([]UserAssignment, error) {
	out := make([]UserAssignment, 0, len(userIDs))
	err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		rd, obj, err := assignmentTarget(ctx, tx, roleDefinitionID, objectID)
		if err != nil {
			return err
		}
		rec := assignmentRecorder{tx: tx, actor: actor, op: audit.Associate, assigneeType: audit.TypeUser, rd: &rd, obj: obj}
		for _, userID := range userIDs {
			a, created, err := insertAssignment[UserAssignment](ctx, tx, "role_user_assignments", "user_id", userAssignmentColumns,
				rd, userID, obj, actor, map[string]func() *core.ValidationError{
					"role_user_assignments_user_id_fkey": func() *core.ValidationError { return core.FieldError("user", invalidPK(userID)) },
				})
			if err != nil {
				return err
			}
			out = append(out, a)
			if !created {
				continue
			}
			if err := rec.record(ctx, userID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AssignTeam 把角色指派給團隊，規則同 AssignUser，另外依 AWX 的設定限制團隊可以擁有的角色
// （ADR 0025）：不能是全域角色、團隊上的角色、含 member_organization 或 member_team 的組織角色。
// 角色在交易中鎖住，檢查到建立指派之間不會被 UpdateRoleDefinition 修改。
func (s *Service) AssignTeam(ctx context.Context, actor *int64, roleDefinitionID, teamID int64, objectID *int64) (TeamAssignment, error) {
	var a TeamAssignment
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if _, err := q.ShareRoleDefinition(ctx, roleDefinitionID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return core.FieldError("role_definition", invalidPK(roleDefinitionID))
			}
			return err
		}
		rd, obj, err := assignmentTarget(ctx, tx, roleDefinitionID, objectID)
		if err != nil {
			return err
		}
		if err := validateTeamRole(&rd); err != nil {
			return err
		}
		var created bool
		a, created, err = insertAssignment[TeamAssignment](ctx, tx, "role_team_assignments", "team_id", teamAssignmentColumns,
			rd, teamID, obj, actor, map[string]func() *core.ValidationError{
				"role_team_assignments_team_id_fkey": func() *core.ValidationError { return core.FieldError("team", invalidPK(teamID)) },
			})
		if err != nil || !created {
			return err
		}
		rec := assignmentRecorder{tx: tx, actor: actor, op: audit.Associate, assigneeType: audit.TypeTeam, rd: &rd, obj: obj}
		return rec.record(ctx, teamID)
	})
	return a, err
}

// UnassignUser 刪除使用者在物件上（objectID 為 nil 時是全域）的角色；沒有這個指派時回傳 core.ErrNotFound。
func (s *Service) UnassignUser(ctx context.Context, actor *int64, roleDefinitionID, userID int64, objectID *int64) error {
	n, err := s.UnassignUsers(ctx, actor, roleDefinitionID, []int64{userID}, objectID)
	if err == nil && n == 0 {
		return core.ErrNotFound
	}
	return err
}

// UnassignUsers 在一個交易中刪除多個使用者在物件上（objectID 為 nil 時是全域）的角色，略過沒有這個指派的
// 使用者，回傳刪除的數量。角色不存在時回傳 core.ErrNotFound。
func (s *Service) UnassignUsers(ctx context.Context, actor *int64, roleDefinitionID int64, userIDs []int64, objectID *int64) (int, error) {
	return s.unassign(ctx, actor, audit.TypeUser, userIDs, roleDefinitionID, objectID, func(q *db.Queries, userID int64, contentType *string) (int64, error) {
		return q.DeleteUserAssignmentOf(ctx, db.DeleteUserAssignmentOfParams{
			UserID: userID, RoleDefinitionID: roleDefinitionID, ContentType: contentType, ObjectID: objectID,
		})
	})
}

// UnassignTeam 刪除團隊在物件上（objectID 為 nil 時是全域）的角色；沒有這個指派時回傳 core.ErrNotFound。
func (s *Service) UnassignTeam(ctx context.Context, actor *int64, roleDefinitionID, teamID int64, objectID *int64) error {
	n, err := s.unassign(ctx, actor, audit.TypeTeam, []int64{teamID}, roleDefinitionID, objectID, func(q *db.Queries, teamID int64, contentType *string) (int64, error) {
		return q.DeleteTeamAssignmentOf(ctx, db.DeleteTeamAssignmentOfParams{
			TeamID: teamID, RoleDefinitionID: roleDefinitionID, ContentType: contentType, ObjectID: objectID,
		})
	})
	if err == nil && n == 0 {
		return core.ErrNotFound
	}
	return err
}

// unassign 在交易中以 remove 刪除 assigneeType 的 assigneeIDs 的指派並記錄，回傳刪除的數量。
func (s *Service) unassign(ctx context.Context, actor *int64, assigneeType string, assigneeIDs []int64, roleDefinitionID int64, objectID *int64,
	remove func(q *db.Queries, assigneeID int64, contentType *string) (int64, error),
) (int, error) {
	removed := 0
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		rd, err := get[RoleDefinition](ctx, tx, RoleDefinitionSchema, roleDefinitionColumns, roleDefinitionID)
		if err != nil {
			return err
		}
		contentType := objectType(&rd, objectID)
		var obj *Object
		if contentType != nil {
			obj = &Object{Type: *contentType, ID: *objectID}
		}
		rec := assignmentRecorder{tx: tx, actor: actor, op: audit.Disassociate, assigneeType: assigneeType, rd: &rd, obj: obj}
		for _, id := range assigneeIDs {
			n, err := remove(q, id, contentType)
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			if err := rec.record(ctx, id); err != nil {
				return err
			}
			removed++
		}
		return nil
	})
	return removed, err
}

// RemoveObjectAssignments 在交易 tx 中刪除物件 obj 上所有的角色指派並記錄，給物件不能再有指派時使用（execution
// environment 改為全域，ADR 0050）。obj 要先以 FOR UPDATE 鎖住，擋住同時建立的指派（LockObject）；紀錄屬於 obj 這時
// 所屬的組織，所以要在修改組織之前呼叫。
func RemoveObjectAssignments(ctx context.Context, tx pgx.Tx, actor *int64, obj Object) error {
	for _, k := range []struct{ typ, table, column string }{
		{audit.TypeUser, "role_user_assignments", "user_id"}, {audit.TypeTeam, "role_team_assignments", "team_id"},
	} {
		// 資料表與欄位的名稱是上面的常數。
		rows, err := tx.Query(ctx, "DELETE FROM "+k.table+" WHERE content_type = $1 AND object_id = $2 RETURNING role_definition_id, "+k.column,
			obj.Type, obj.ID)
		if err != nil {
			return err
		}
		type removed struct{ RoleID, AssigneeID int64 }
		items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[removed])
		if err != nil {
			return err
		}
		for _, a := range items {
			rd, err := get[RoleDefinition](ctx, tx, RoleDefinitionSchema, roleDefinitionColumns, a.RoleID)
			if err != nil {
				return err
			}
			rec := assignmentRecorder{tx: tx, actor: actor, op: audit.Disassociate, assigneeType: k.typ, rd: &rd, obj: &obj}
			if err := rec.record(ctx, a.AssigneeID); err != nil {
				return err
			}
		}
	}
	return nil
}

// objectType 回傳指派的 content_type：有物件時是角色的資源類型，全域時為 nil。
func objectType(rd *RoleDefinition, objectID *int64) *string {
	if objectID == nil {
		return nil
	}
	return rd.ContentType
}

// assignmentTarget 讀取角色並檢查物件與角色的資源類型是否相符。訊息沿用 DAB。
// 角色的資源類型來自資料庫，可能是較新版本的 migration 加入、這個版本不認得的類型，
// 這時回傳驗證錯誤。
func assignmentTarget(ctx context.Context, conn db.DBTX, roleDefinitionID int64, objectID *int64) (RoleDefinition, *Object, error) {
	rd, err := get[RoleDefinition](ctx, conn, RoleDefinitionSchema, roleDefinitionColumns, roleDefinitionID)
	if errors.Is(err, core.ErrNotFound) {
		return rd, nil, core.FieldError("role_definition", invalidPK(roleDefinitionID))
	}
	if err != nil {
		return rd, nil, err
	}
	switch {
	case rd.ContentType != nil && !ValidContentType(*rd.ContentType):
		return rd, nil, core.FieldError("role_definition", fmt.Sprintf("Object with model=%s does not exist.", *rd.ContentType))
	case rd.ContentType == nil && objectID != nil:
		return rd, nil, core.FieldError("object_id", "System role does not allow for object assignment")
	case rd.ContentType != nil && objectID == nil:
		return rd, nil, core.FieldError("object_id", "Object must be specified for this role assignment")
	case objectID == nil:
		return rd, nil, nil
	}
	return rd, &Object{Type: *rd.ContentType, ID: *objectID}, nil
}

// LockObject 在交易中以 FOR KEY SHARE 鎖住 obj，直到交易結束：擋住刪除物件與修改它的唯一欄位（名稱等）。
// 物件不存在時回傳 object_id 的欄位錯誤，與 AssignUser 相同。不認得的資源類型不鎖，由指派回報錯誤。
func (s *Service) LockObject(ctx context.Context, obj Object) error {
	t := types[obj.Type]
	if t == nil {
		return nil
	}
	// table 來自 registry，不是使用者輸入。
	tag, err := s.conn.Exec(ctx, "SELECT 1 FROM "+t.table+" WHERE id = $1 FOR KEY SHARE", obj.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return core.FieldError("object_id", invalidPK(obj.ID))
	}
	return nil
}

// validateTeamRole 檢查團隊可以擁有這個角色（同 DAB 的 validate_team_assignment_enabled 與
// validate_global_assignment，依 AWX 的設定）。同 DAB，組織角色只看 member_organization 與
// member_team：團隊成員關係只由 member_team 決定，其他團隊 permission 不會讓團隊擁有其他團隊。
func validateTeamRole(rd *RoleDefinition) error {
	ve := &core.ValidationError{}
	switch rd.contentType() {
	case "":
		// ANSIBLE_BASE_ALLOW_SINGLETON_TEAM_ROLES = False
		ve.AddNonField("Global roles are not enabled for teams")
	case TypeTeam:
		// ANSIBLE_BASE_ALLOW_TEAM_PARENTS = False
		ve.AddNonField("Assigning team permissions to other teams is not allowed")
	case types[TypeTeam].parent:
		// ANSIBLE_BASE_ALLOW_TEAM_ORG_MEMBER = False、ANSIBLE_BASE_ALLOW_TEAM_ORG_ADMIN = False
		switch {
		case rd.HasPermission(MemberOrganization):
			ve.AddNonField("Assigning organization member permission to teams is not allowed")
		case rd.HasPermission(MemberTeam):
			ve.AddNonField("Assigning organization permissions that manage other teams is not allowed")
		}
	}
	return ve.Err()
}

// insertAssignment 建立指派。subjectColumn／subjectID 是被指派的對象（user_id 或 team_id），
// createdBy 是執行操作的使用者。物件以 FOR KEY SHARE 鎖住，避免同時被刪除而留下指派；
// 物件不存在時不插入。相同的指派已經存在時回傳既有的指派，created 為 false；在讀取之前又被同時撤銷時重新插入。
func insertAssignment[T any](ctx context.Context, conn db.DBTX, table, subjectColumn, columns string,
	rd RoleDefinition, subjectID int64, obj *Object, createdBy *int64, errs map[string]func() *core.ValidationError,
) (a T, created bool, err error) {
	var zero T
	var contentType *string
	var objectID *int64
	exists := "TRUE"
	if obj != nil {
		contentType, objectID = &obj.Type, &obj.ID
		// table 來自 registry，不是使用者輸入。
		exists = "EXISTS (SELECT 1 FROM " + types[obj.Type].table + " WHERE id = $4 FOR KEY SHARE)"
	}
	cols := expand(columns, table)
	insert := "INSERT INTO " + table + " (role_definition_id, " + subjectColumn + ", content_type, object_id, created_by_id) " +
		"SELECT $1::bigint, $2::bigint, $3::text, $4::bigint, $5::bigint WHERE " + exists +
		" ON CONFLICT DO NOTHING RETURNING " + cols
	existing := "SELECT " + cols + " FROM " + table + " WHERE role_definition_id = $1 AND " + subjectColumn + " = $2 " +
		"AND content_type IS NOT DISTINCT FROM $3::text AND object_id IS NOT DISTINCT FROM $4::bigint"
	// 讀取角色之後被刪除。
	errs[table+"_role_definition_id_fkey"] = func() *core.ValidationError {
		return core.FieldError("role_definition", invalidPK(rd.ID))
	}
	query := func(sql string, args ...any) ([]T, error) {
		rows, err := conn.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowToStructByName[T])
	}
	for range 2 {
		items, err := query(insert, rd.ID, subjectID, contentType, objectID, createdBy)
		if err != nil {
			return zero, false, constraintError(err, errs)
		}
		if len(items) == 1 {
			return items[0], true, nil
		}
		// 沒有插入：已經有相同的指派，或物件不存在。
		items, err = query(existing, rd.ID, subjectID, contentType, objectID)
		if err != nil {
			return zero, false, err
		}
		if len(items) == 1 {
			return items[0], false, nil
		}
	}
	if objectID != nil {
		return zero, false, core.FieldError("object_id", invalidPK(*objectID))
	}
	// 全域指派兩次都在衝突後被同時撤銷，極少見；回傳錯誤讓呼叫端重試。
	return zero, false, errors.New("rbac: assignment was removed concurrently")
}

// expand 把欄位清單中的 {t} 換成 table（INSERT 的 RETURNING 不能使用別名）。
func expand(columns, table string) string { return strings.ReplaceAll(columns, "{t}", table) }
