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

// CheckUserAssignee 檢查 target 能不能擁有 rd 在物件 objectID 上的角色，與 actor 的權限無關。目前只有
// credential 有限制：對象要是 credential 的組織的成員；個人的 credential 只有 superuser 能分享給別人。
// 對象是 superuser 時不限制。不能擁有時回傳 *AssigneeError。
func (s *Service) CheckUserAssignee(ctx context.Context, actor, target identity.User, rd RoleDefinition, objectID *int64) error {
	if rd.contentType() != TypeCredential || objectID == nil || target.IsSuperuser {
		return nil
	}
	org, err := s.credentialOrganization(ctx, *objectID)
	if err != nil {
		return err
	}
	if org == nil {
		if actor.IsSuperuser || actor.ID == target.ID {
			return nil
		}
		return &AssigneeError{"You cannot grant private credential access to another user"}
	}
	ok, err := s.exists(ctx, func(arg argFunc) string {
		return "SELECT 1 WHERE " + arg(*org) + "::bigint IN (" + accessibleIDsSQL(arg, target.ID, MemberOrganization) + ")"
	})
	if err != nil || ok {
		return err
	}
	return &AssigneeError{"You cannot grant credential access to a User not in the credentials' organization"}
}

// CheckTeamAssignee 同 CheckUserAssignee，對象是團隊：要屬於 credential 的組織，個人的 credential 不能
// 指派給團隊。
func (s *Service) CheckTeamAssignee(ctx context.Context, teamID int64, rd RoleDefinition, objectID *int64) error {
	if rd.contentType() != TypeCredential || objectID == nil {
		return nil
	}
	org, err := s.credentialOrganization(ctx, *objectID)
	if err != nil {
		return err
	}
	if org != nil {
		ok, err := s.exists(ctx, func(arg argFunc) string {
			return "SELECT 1 FROM teams WHERE id = " + arg(teamID) + " AND organization_id = " + arg(*org)
		})
		if err != nil || ok {
			return err
		}
	}
	return &AssigneeError{"You cannot grant credential access to a Team not in the credentials' organization"}
}

// credentialOrganization 回傳 credential 的組織，個人的為 nil。不存在時是 object_id 的欄位錯誤。
func (s *Service) credentialOrganization(ctx context.Context, id int64) (*int64, error) {
	var org *int64
	err := s.conn.QueryRow(ctx, "SELECT organization_id FROM credentials WHERE id = $1", id).Scan(&org)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, core.FieldError("object_id", invalidPK(id))
	}
	return org, err
}
