package rbac

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/db"
)

// RoleDefinition 是一組 permission 與它適用的資源類型（ADR 0025）。
type RoleDefinition struct {
	ID          int64  `db:"id"`
	Name        string `db:"name"`
	Description string `db:"description"`
	// Managed 是內建角色，不能修改或刪除。
	Managed bool `db:"managed"`
	// ContentType 是適用的資源類型；nil 是全域角色。
	ContentType  *string   `db:"content_type"`
	Created      time.Time `db:"created"`
	Modified     time.Time `db:"modified"`
	CreatedByID  *int64    `db:"created_by_id"`
	ModifiedByID *int64    `db:"modified_by_id"`
	Permissions  []string  `db:"permissions"` // 依名稱排序
}

// HasPermission 回傳角色是否包含 permission。
func (rd *RoleDefinition) HasPermission(perm string) bool {
	_, ok := slices.BinarySearch(rd.Permissions, perm)
	return ok
}

func (rd *RoleDefinition) contentType() string {
	if rd.ContentType == nil {
		return ""
	}
	return *rd.ContentType
}

const roleDefinitionColumns = "{t}.id, {t}.name, {t}.description, {t}.managed, {t}.content_type, " +
	"ARRAY(SELECT p.permission FROM role_definition_permissions p WHERE p.role_definition_id = {t}.id " +
	"ORDER BY p.permission) AS permissions, " +
	"{t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id"

// msgBlank 是 DRF 必填欄位為空字串時的訊息。DAB 的 name 是 TextField，不限長度。
const msgBlank = "This field may not be blank."

// MsgRoleNameTaken 是 DRF 的 UniqueValidator 的訊息（model 的 verbose_name 為 role definition）。
const MsgRoleNameTaken = "Role definition with this name already exists."

func roleDefinitionConstraints() map[string]func() *core.ValidationError {
	return map[string]func() *core.ValidationError{
		"role_definitions_name_key": func() *core.ValidationError {
			return core.FieldError("name", MsgRoleNameTaken)
		},
	}
}

// ListRoleDefinitions 回傳符合查詢（以 RoleDefinitionSchema 組成）的一頁 role definition。
func (s *Service) ListRoleDefinitions(ctx context.Context, q *query.Query, limit, offset int) ([]RoleDefinition, error) {
	return list[RoleDefinition](ctx, s.conn, RoleDefinitionSchema, q, roleDefinitionColumns, limit, offset)
}

// CountRoleDefinitions 回傳符合查詢的 role definition 數。
func (s *Service) CountRoleDefinitions(ctx context.Context, q *query.Query) (int64, error) {
	return count(ctx, s.conn, RoleDefinitionSchema, q)
}

// GetRoleDefinition 以 id 查詢 role definition；不存在時回傳 core.ErrNotFound。
func (s *Service) GetRoleDefinition(ctx context.Context, id int64) (RoleDefinition, error) {
	return get[RoleDefinition](ctx, s.conn, RoleDefinitionSchema, roleDefinitionColumns, id)
}

// GetRoleDefinitionByName 以名稱查詢 role definition（例如內建角色）；不存在時回傳 core.ErrNotFound。
func (s *Service) GetRoleDefinitionByName(ctx context.Context, name string) (RoleDefinition, error) {
	q := query.New(RoleDefinitionSchema)
	q.And(RoleDefinitionSchema.Eq("name", name))
	items, err := s.ListRoleDefinitions(ctx, q, 1, 0)
	if err != nil {
		return RoleDefinition{}, err
	}
	if len(items) == 0 {
		return RoleDefinition{}, core.ErrNotFound
	}
	return items[0], nil
}

// CreateRoleDefinition 建立自訂角色。rd 的 ID、Managed 與時間欄位會被忽略。
func (s *Service) CreateRoleDefinition(ctx context.Context, actor *int64, rd RoleDefinition) (RoleDefinition, error) {
	var out RoleDefinition
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		perms, err := validateRoleDefinition(&rd, nameTaken(ctx, q, 0))
		if err != nil {
			return err
		}
		row, err := q.CreateRoleDefinition(ctx, db.CreateRoleDefinitionParams{
			Name: rd.Name, Description: rd.Description, ContentType: rd.ContentType, Permissions: perms, ActorID: actor,
		})
		if err != nil {
			return constraintError(err, roleDefinitionConstraints())
		}
		out = RoleDefinition(row)
		return recordRoleDefinition(ctx, tx, actor, audit.Create, out, roleDefinitionAudit.Values(out))
	})
	return out, err
}

// UpdateRoleDefinition 以 rd 的名稱、說明與 permission 更新 id 為 rd.ID 的自訂角色。
// 適用的資源類型不能修改，rd.ContentType 會被忽略（同 DAB 的詳細頁 serializer）。
// 角色已經指派給團隊時，新的 permission 也要符合團隊的限制（validateTeamRole），
// 否則修改角色就能繞過 AssignTeam 的檢查；DAB 沒有這項檢查（ADR 0025）。
// 不存在時回傳 core.ErrNotFound；內建角色回傳 ErrManagedRole。
func (s *Service) UpdateRoleDefinition(ctx context.Context, actor *int64, rd RoleDefinition) (RoleDefinition, error) {
	return s.ModifyRoleDefinition(ctx, actor, rd.ID, func(cur *RoleDefinition) error {
		cur.Name, cur.Description, cur.Permissions = rd.Name, rd.Description, rd.Permissions
		return nil
	})
}

// ModifyRoleDefinition 同 UpdateRoleDefinition，但以 change 修改鎖住後讀到的內容：只修改部分欄位時，
// 不會以舊的內容蓋掉同時進行的修改。change 回傳錯誤時不寫入，原樣回傳。
func (s *Service) ModifyRoleDefinition(ctx context.Context, actor *int64, id int64, change func(rd *RoleDefinition) error) (RoleDefinition, error) {
	var out RoleDefinition
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// 鎖住角色，與 AssignTeam 互斥。
		if _, err := q.LockRoleDefinition(ctx, id); err != nil {
			return notFound(err)
		}
		cur, err := get[RoleDefinition](ctx, tx, RoleDefinitionSchema, roleDefinitionColumns, id)
		if err != nil {
			return err
		}
		if cur.Managed {
			return ErrManagedRole
		}
		rd := cur
		if err := change(&rd); err != nil {
			return err
		}
		rd.ID, rd.ContentType = cur.ID, cur.ContentType
		perms, err := validateRoleDefinition(&rd, nameTaken(ctx, q, rd.ID))
		if err != nil {
			return err
		}
		teams, err := q.RoleDefinitionHasTeamAssignments(ctx, rd.ID)
		if err != nil {
			return err
		}
		if teams {
			next := rd
			next.Permissions = perms
			if err := validateTeamRole(&next); err != nil {
				return err
			}
		}
		row, err := q.UpdateRoleDefinition(ctx, db.UpdateRoleDefinitionParams{
			ID: rd.ID, Name: rd.Name, Description: rd.Description, Permissions: perms, ActorID: actor,
		})
		if err != nil {
			return constraintError(err, roleDefinitionConstraints())
		}
		out = RoleDefinition(row)
		changes := roleDefinitionAudit.Diff(cur, out)
		if len(changes) == 0 {
			return nil
		}
		return recordRoleDefinition(ctx, tx, actor, audit.Update, out, changes)
	})
	return out, err
}

// LockUserRoles 在刪除使用者的交易中，鎖住他有的與他指派過的角色，直到交易結束（ADR 0030）。
// 必須已經鎖住這個使用者，所以之後不會再有新的指派。
//
// 刪除角色與刪除使用者都會修改指派（cascade 與 created_by_id 的 SET NULL），但順序不同，同時進行會
// deadlock。先鎖住角色時，刪除角色的交易在修改任何指派之前就會等待，反之亦然。FOR KEY SHARE 不擋
// 指派與其他使用者的刪除。
func (s *Service) LockUserRoles(ctx context.Context, userID int64) error {
	_, err := s.q.ShareRoleDefinitionsOfUser(ctx, userID)
	return err
}

// DeleteRoleDefinition 刪除自訂角色，它的指派一併刪除。不存在時回傳 core.ErrNotFound；
// 內建角色回傳 ErrManagedRole。
func (s *Service) DeleteRoleDefinition(ctx context.Context, actor *int64, id int64) error {
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// 鎖住後讀取，記錄的是刪除前最後的內容。
		if _, err := q.LockRoleDefinition(ctx, id); err != nil {
			return notFound(err)
		}
		cur, err := get[RoleDefinition](ctx, tx, RoleDefinitionSchema, roleDefinitionColumns, id)
		if err != nil {
			return err
		}
		if cur.Managed {
			return ErrManagedRole
		}
		if _, err := q.DeleteRoleDefinition(ctx, id); err != nil {
			return err
		}
		return recordRoleDefinition(ctx, tx, actor, audit.Delete, cur, roleDefinitionAudit.Values(cur))
	})
}

// validateRoleDefinition 依 AWX 的設定檢查自訂角色（ADR 0025），回傳排序、去除重複的 permission。
// 訊息沿用 DAB。taken 查詢名稱是否已被其他角色使用，只在名稱本身合法時呼叫。
func validateRoleDefinition(rd *RoleDefinition, taken func(name string) (bool, error)) ([]string, error) {
	ve := &core.ValidationError{}
	checkText(ve, "name", rd.Name, true)
	checkText(ve, "description", rd.Description, false)
	if len(ve.Fields["name"]) == 0 {
		// DRF 的 UniqueValidator 是欄位的驗證，在欄位本身合法時執行。checkText 的錯誤只寫入
		// Fields["name"]，以此判斷名稱是否合法。
		dup, err := taken(rd.Name)
		if err != nil {
			return nil, err
		}
		if dup {
			ve.AddField("name", MsgRoleNameTaken)
		}
	}
	// 同 DRF：欄位的驗證失敗時不執行跨欄位的驗證（serializer 的 validate），只回傳欄位錯誤（#39）。
	if err := ve.Err(); err != nil {
		return nil, err
	}
	perms := slices.Clone(rd.Permissions)
	slices.Sort(perms)
	perms = slices.Compact(perms)
	if perms == nil {
		perms = []string{}
	}

	ct := rd.contentType()
	switch {
	case rd.ContentType == nil:
		// ANSIBLE_BASE_ALLOW_SINGLETON_ROLES_API = False
		ve.AddField("content_type", "System-wide roles are not enabled")
		return nil, ve
	case !ValidContentType(ct):
		ve.AddField("content_type", fmt.Sprintf("Object with model=%s does not exist.", ct))
		return nil, ve
	case ct == TypeTeam:
		// ANSIBLE_BASE_ALLOW_CUSTOM_TEAM_ROLES = False
		ve.AddNonField("Creating custom roles for teams is disabled")
		return nil, ve
	}
	for _, p := range perms {
		if t := permissionType(p); t != nil && t.name == TypeTeam {
			ve.AddNonField("Creating custom roles that include team permissions is disabled")
			return nil, ve
		}
	}

	allowed := AllowedPermissions(ct)
	var invalid []string
	for _, p := range perms {
		if t := permissionType(p); t == nil || !slices.Contains(allowed[t.name], p) {
			invalid = append(invalid, fmt.Sprintf("%q", p))
		}
	}
	if len(invalid) > 0 {
		ve.AddField("permissions", fmt.Sprintf("Permissions %s are not valid for %s roles", strings.Join(invalid, ", "), ct))
		return nil, ve
	}
	// 同 DAB 的 check_view_permission_criteria 與 check_has_change_with_delete
	// （ANSIBLE_BASE_ROLES_REQUIRE_VIEW、ANSIBLE_BASE_DELETE_REQUIRE_CHANGE）。
	for _, name := range typeOrder {
		var local []string
		for _, p := range allowed[name] {
			if !isAdd(p) && slices.Contains(perms, p) {
				local = append(local, p)
			}
		}
		if len(local) == 0 {
			continue
		}
		slices.Sort(local)
		if types[name].hasView() && !slices.Contains(local, "view_"+name) {
			ve.AddField("permissions", fmt.Sprintf("Permissions for model %s needs to include view, got: %s", name, strings.Join(local, ", ")))
			return nil, ve
		}
		if slices.Contains(local, "delete_"+name) && !slices.Contains(local, "change_"+name) {
			ve.AddField("permissions", fmt.Sprintf("Permissions for model %s needs to include change, got: %s", name, strings.Join(local, ", ")))
			return nil, ve
		}
	}
	return perms, ve.Err()
}

// RoleDefinitionNameTaken 回傳名稱是否已被 id 以外的角色使用（建立時 id 為 0）。只用來回報錯誤：
// 其他欄位有錯誤而不會寫入時，API 仍要一併回報名稱重複（同 DRF，#86）。
func (s *Service) RoleDefinitionNameTaken(ctx context.Context, name string, id int64) (bool, error) {
	return nameTaken(ctx, s.q, id)(name)
}

// nameTaken 回傳查詢名稱是否已被 id 以外的角色使用的函式，給 validateRoleDefinition。
func nameTaken(ctx context.Context, q *db.Queries, id int64) func(string) (bool, error) {
	return func(name string) (bool, error) {
		return q.RoleDefinitionNameTaken(ctx, db.RoleDefinitionNameTakenParams{Name: name, ID: id})
	}
}

// checkText 檢查必填與 NUL 字元（PostgreSQL 的 text 不能存 NUL）。
func checkText(ve *core.ValidationError, field, value string, required bool) {
	switch {
	case strings.ContainsRune(value, 0):
		ve.AddField(field, "Null characters are not allowed.")
	case required && value == "":
		ve.AddField(field, msgBlank)
	}
}
