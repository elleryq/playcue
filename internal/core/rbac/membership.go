package rbac

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
)

// 內建角色的名稱（由 migration 建立，見 ManagedRoles）。
const (
	OrganizationAdmin  = "Organization Admin"
	OrganizationMember = "Organization Member"
	TeamAdmin          = "Team Admin"
	TeamMember         = "Team Member"
)

// directAssignmentSQL 是「使用者 user 在 contentType 的物件 object 上有內建角色 roles 之一的直接指派」
// 的 EXISTS。只看使用者自己的指派，不看所屬團隊的指派與繼承自父物件的角色，與 AWX 的成員列表
// （member_role.members 等）相同。
func directAssignmentSQL(arg func(any) string, user, contentType, object string, roles []string) string {
	return "EXISTS (SELECT 1 FROM role_user_assignments a JOIN role_definitions rd ON rd.id = a.role_definition_id" +
		" WHERE a.user_id = " + user + " AND a.content_type = " + arg(contentType) + " AND a.object_id = " + object +
		" AND rd.managed AND rd.name = ANY (" + arg(roles) + "::text[]))"
}

// DirectUsers 回傳使用者列表的條件：在 obj 上有內建角色 roles 之一的直接指派，例如組織的成員
// （Organization Member）。
func DirectUsers(obj Object, roles ...string) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		return directAssignmentSQL(arg, t+".id", obj.Type, arg(obj.ID), roles)
	})
}

// DirectObjects 回傳 contentType 的物件列表的條件：使用者 userID 在物件上有內建角色 roles 之一的
// 直接指派，例如使用者所屬的組織。
func DirectObjects(userID int64, contentType string, roles ...string) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		return directAssignmentSQL(arg, arg(userID), contentType, t+".id", roles)
	})
}

// SetPlatformAuditor 新增（on 為 true）或刪除使用者的 Platform Auditor 全域指派，給 controller API
// 的 is_system_auditor 使用。已經是要求的狀態時不做任何事。權限由呼叫端檢查。
func (s *Service) SetPlatformAuditor(ctx context.Context, actor *int64, userID int64, on bool) error {
	var rdID int64
	err := s.conn.QueryRow(ctx, "SELECT id FROM role_definitions WHERE managed AND name = $1", PlatformAuditor).Scan(&rdID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// migration 建立的內建角色不見了，不是請求的問題。
			return errors.New("rbac: managed role " + PlatformAuditor + " not found")
		}
		return err
	}
	if on {
		_, err = s.AssignUser(ctx, actor, rdID, userID, nil)
		return err
	}
	if err := s.UnassignUser(ctx, actor, rdID, userID, nil); err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	return nil
}
