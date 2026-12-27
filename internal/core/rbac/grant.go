package rbac

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
)

// CanManageAssignment 回傳 actor 能不能在 id 為 objectID 的物件上指派或撤銷角色 rd（ADR 0029）。
// objectID 是 rd 適用的資源類型的物件，全域角色為 nil。
//
//   - superuser 可以；全域角色只有 superuser 可以。
//   - rd 含有 member_organization 或 member_team 時，MANAGE_ORGANIZATION_AUTH 要為 true。
//   - actor 在物件上有 change_<type> 與 rd 中的每個 permission，不能授予自己沒有的權限。
//
// 指派給使用者時另外以 CanAssignUser 檢查對象。
func (s *Service) CanManageAssignment(ctx context.Context, actor identity.User, rd RoleDefinition, objectID *int64) (bool, error) {
	switch {
	case actor.IsSuperuser:
		return true, nil
	case rd.ContentType == nil || objectID == nil:
		return false, nil
	}
	if rd.HasPermission(MemberOrganization) || rd.HasPermission(MemberTeam) {
		if manage, err := s.setting(ctx, manageOrganizationAuth); err != nil || !manage {
			return false, err
		}
	}
	need := append(slices.Clone(rd.Permissions), "change_"+*rd.ContentType)
	return s.exists(ctx, func(arg argFunc) string {
		return "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM unnest(" + arg(need) + "::text[]) AS need (permission) WHERE NOT " +
			holdsSQL(arg, actor.ID, arg(*rd.ContentType)+"::text", arg(*objectID)+"::bigint") + ")"
	})
}

// CanUnassignTeam 回傳 actor 能不能撤銷團隊 teamID 在物件上的角色 rd：CanManageAssignment，或對團隊有
// change_team（DAB 的 check_can_remove_assignment，ADR 0030）。其他組織的管理者指派角色給團隊之後，
// 團隊的成員可能因此不能由原本的管理者修改（ADR 0027），所以管理團隊的人要能撤銷。
func (s *Service) CanUnassignTeam(ctx context.Context, actor identity.User, teamID int64, rd RoleDefinition, objectID *int64) (bool, error) {
	ok, err := s.CanManageAssignment(ctx, actor, rd, objectID)
	if err != nil || ok {
		return ok, err
	}
	return s.Has(ctx, actor, ChangeTeam, &Object{Type: TypeTeam, ID: teamID})
}

// CanAssignUser 回傳 actor 能不能把角色 rd 指派給 target：CanManageAssignment，而且 rd 含有
// member_organization 時要能管理 target（ADR 0029）。成為組織的成員會影響誰能修改這個使用者，所以
// target 不能是 superuser，actor 也要涵蓋他所有的權限；target 可以不屬於任何組織（AWX 的
// allow_orphans）。看不看得到 target 由呼叫端檢查。
func (s *Service) CanAssignUser(ctx context.Context, actor, target identity.User, rd RoleDefinition, objectID *int64) (bool, error) {
	ok, err := s.CanManageAssignment(ctx, actor, rd, objectID)
	if err != nil || !ok || actor.IsSuperuser || !rd.HasPermission(MemberOrganization) {
		return ok, err
	}
	if target.IsSuperuser {
		return false, nil
	}
	return s.exists(ctx, func(arg argFunc) string { return coversUserSQL(arg, actor.ID, target.ID) })
}

// AssigneeError 表示對象不能擁有這個物件上的角色（ADR 0044）。訊息沿用 AWX，由 API 層回 400。
type AssigneeError struct{ Message string }

func (e *AssigneeError) Error() string { return e.Message }

// CheckUserAssignee 檢查 target 能不能擁有 rd 在物件 objectID 上的角色，與 actor 的權限無關。不能擁有時回傳
// *AssigneeError。有限制的類型：
//
//   - credential：對象要是 credential 的組織的成員；個人的 credential 只有 superuser 能分享給別人。
//   - execution environment：對象要看得到它的組織；全域的不能指派（ADR 0050）。
//
// 對象是 superuser 時不限制，但全域的 execution environment 一律不能指派。
func (s *Service) CheckUserAssignee(ctx context.Context, actor, target identity.User, rd RoleDefinition, objectID *int64) error {
	perm, message := "", ""
	switch rd.contentType() {
	case TypeCredential:
		perm, message = MemberOrganization, "You cannot grant credential access to a User not in the credentials' organization"
	case TypeExecutionEnvironment:
		perm, message = ViewOrganization, "User must have view permission to Execution Environment organization"
	default:
		return nil
	}
	if objectID == nil {
		return nil
	}
	org, err := s.objectOrganization(ctx, Object{Type: *rd.ContentType, ID: *objectID})
	switch {
	case err != nil:
		return err
	case org == nil && rd.contentType() == TypeExecutionEnvironment:
		return errGlobalEnvironment()
	case target.IsSuperuser:
		return nil
	case org == nil:
		if actor.IsSuperuser || actor.ID == target.ID {
			return nil
		}
		return &AssigneeError{"You cannot grant private credential access to another user"}
	}
	ok, err := s.Has(ctx, target, perm, &Object{Type: TypeOrganization, ID: *org})
	if err != nil || ok {
		return err
	}
	return &AssigneeError{message}
}

func errGlobalEnvironment() error {
	return &AssigneeError{"Can not assign object roles to global Execution Environments"}
}

// CheckTeamAssignee 同 CheckUserAssignee，對象是團隊：要屬於 credential 的組織（個人的 credential 不能指派給
// 團隊）；execution environment 則是屬於它的組織，或在組織上有含 view_organization 的角色。
func (s *Service) CheckTeamAssignee(ctx context.Context, teamID int64, rd RoleDefinition, objectID *int64) error {
	typ := rd.contentType()
	if typ != TypeCredential && typ != TypeExecutionEnvironment || objectID == nil {
		return nil
	}
	org, err := s.objectOrganization(ctx, Object{Type: typ, ID: *objectID})
	if err != nil {
		return err
	}
	if org != nil {
		ok, err := s.exists(ctx, func(arg argFunc) string {
			team, id := arg(teamID), arg(*org)
			sql := "SELECT 1 FROM teams WHERE id = " + team + " AND organization_id = " + id
			if typ == TypeExecutionEnvironment {
				sql += " UNION ALL SELECT 1 FROM role_team_assignments a JOIN role_definition_permissions p" +
					" ON p.role_definition_id = a.role_definition_id AND p.permission = " + quote(ViewOrganization) +
					" WHERE a.team_id = " + team + " AND a.content_type = " + quote(TypeOrganization) + " AND a.object_id = " + id
			}
			return sql
		})
		if err != nil || ok {
			return err
		}
	}
	switch {
	case typ == TypeCredential:
		return &AssigneeError{"You cannot grant credential access to a Team not in the credentials' organization"}
	case org == nil:
		return errGlobalEnvironment()
	}
	return &AssigneeError{"Team must have view permission to Execution Environment organization"}
}

// objectOrganization 回傳物件的組織，沒有組織時為 nil。不存在時是 object_id 的欄位錯誤。
func (s *Service) objectOrganization(ctx context.Context, obj Object) (*int64, error) {
	t := types[obj.Type]
	var org *int64
	// 資料表與欄位的名稱來自 registry，不是使用者輸入。
	err := s.conn.QueryRow(ctx, "SELECT "+t.parentColumn+" FROM "+t.table+" WHERE id = $1", obj.ID).Scan(&org)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, core.FieldError("object_id", invalidPK(obj.ID))
	}
	return org, err
}
