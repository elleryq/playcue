package identityapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// SetTeamGrant 指派（on 為 true）或撤銷團隊的角色，其他同 SetGrant：依序鎖住團隊與物件、actor。
func (s *Service) SetTeamGrant(ctx context.Context, rb *rbac.Service, teamID int64, g Grant, on bool, check CreateCheck) (rbac.TeamAssignment, error) {
	var out rbac.TeamAssignment
	lock := func(ctx context.Context, tx pgx.Tx) error {
		if !on || g.ObjectID == nil || g.Role.ContentType == nil {
			return nil
		}
		// 與刪除組織的順序相同：組織、團隊、其他物件。指派的外鍵也會鎖住團隊，不先鎖會與刪除組織 deadlock。
		rb, obj := rb.WithTx(tx), rbac.Object{Type: *g.Role.ContentType, ID: *g.ObjectID}
		if obj.Type == rbac.TypeOrganization {
			return rb.LockObject(ctx, obj)
		}
		if _, err := tx.Exec(ctx, "SELECT 1 FROM teams WHERE id = $1 FOR KEY SHARE", teamID); err != nil {
			return err // 團隊不存在時由指派回報錯誤
		}
		return rb.LockObject(ctx, obj)
	}
	err := s.Write(ctx, rb, lock, func(ctx context.Context, _ pgx.Tx, rb *rbac.Service, actor identity.User) error {
		err := check(ctx, rb, actor)
		if err != nil {
			return err
		}
		if on {
			out, err = rb.AssignTeam(ctx, ActorID(ctx), g.Role.ID, teamID, g.ObjectID)
			return err
		}
		err = rb.UnassignTeam(ctx, ActorID(ctx), g.Role.ID, teamID, g.ObjectID)
		if errors.Is(err, core.ErrNotFound) {
			return nil
		}
		return err
	})
	return out, err
}

// WithActor 在交易中以 FOR SHARE 鎖住 actor、以最新的內容呼叫 check 後執行 fn；fn 的 rb 使用這個交易。
// rb 必須已經 PinSettings。
//
// 寫入 role definition 一律經過這裡：先鎖使用者、再鎖 role definition，與 SetGrant 的順序相同。
// 否則修改角色的交易鎖住角色後寫入 modified_by（外鍵的 KEY SHARE）等待使用者，同時指派這個角色的交易
// 鎖住使用者後等待角色，會 deadlock（ADR 0030）。
func (s *Service) WithActor(ctx context.Context, rb *rbac.Service, check CreateCheck, fn func(rb *rbac.Service) error) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		actor, err := s.shareActor(ctx, tx)
		if err != nil {
			return err
		}
		txRB := rb.WithTx(tx)
		if err := check(ctx, txRB, actor); err != nil {
			return err
		}
		return fn(txRB)
	})
}

// Write 在一個交易中執行寫入：以 lock 鎖住物件，再以 FOR SHARE 鎖住 actor 並確認請求的憑證還有效，最後執行
// fn。鎖的順序因此是物件、使用者（ADR 0031）。fn 要以最新的 actor 重新檢查權限；它的 rb 使用這個交易。rb 必須
// 已經 PinSettings。
func (s *Service) Write(ctx context.Context, rb *rbac.Service, lock func(ctx context.Context, tx pgx.Tx) error,
	fn func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error,
) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		actor, err := s.shareActor(ctx, tx)
		if err != nil {
			return err
		}
		return fn(ctx, tx, rb.WithTx(tx), actor)
	})
}

// shareActor 在交易中以 FOR SHARE 鎖住 actor 並確認請求的憑證還有效，回傳 actor 最新的內容。actor 已被
// 刪除時回傳 identity.ErrUnknownActor。
func (s *Service) shareActor(ctx context.Context, tx pgx.Tx) (identity.User, error) {
	actor, err := s.Users.WithTx(tx).ShareLockUser(ctx, CurrentUser(ctx).ID)
	if errors.Is(err, core.ErrNotFound) {
		err = identity.ErrUnknownActor
	}
	if err != nil {
		return identity.User{}, err
	}
	return actor, recheck(ctx, tx)
}

// ManagedGrant 回傳物件上的內建角色 role，給成員子端點使用（組織的 users/ 是 Organization Member 等）。
func (s *Service) ManagedGrant(ctx context.Context, role string, objectID int64) (Grant, error) {
	rd, err := s.RBAC.GetRoleDefinitionByName(ctx, role)
	if err != nil {
		// 內建角色由 migration 建立，找不到不是請求的問題：不保留 core.ErrNotFound，避免回 404。
		return Grant{}, fmt.Errorf("managed role %s: %v", role, err) //nolint:errorlint // 見上
	}
	return Grant{Role: rd, ObjectID: &objectID}, nil
}

// Check 回傳指派（on 為 true）或撤銷使用者的 g 的權限檢查（ADR 0029），給 SetGrant 與 SetGrants
// 使用；沒有權限時回傳 denied。
func (g Grant) Check(on bool, denied error) UpdateCheck {
	return func(ctx context.Context, rb *rbac.Service, actor, target identity.User) error {
		var ok bool
		var err error
		if on {
			ok, err = rb.CanAssignUser(ctx, actor, target, g.Role, g.ObjectID)
		} else {
			ok, err = rb.CanManageAssignment(ctx, actor, g.Role, g.ObjectID)
		}
		switch {
		case err != nil:
			return err
		case !ok:
			return denied
		case on:
			return rb.CheckUserAssignee(ctx, actor, target, g.Role, g.ObjectID)
		}
		return nil
	}
}

// ParentGone 把 SetGrants 等的 object_id 錯誤轉成 core.ErrNotFound，給請求中沒有 object_id 的端點使用：
// 物件來自路徑中的父物件（成員子端點）或要刪除的指派，在讀取之後被刪除。
func ParentGone(err error) error {
	if ve, ok := errors.AsType[*core.ValidationError](err); ok && ve.Fields["object_id"] != nil {
		return core.ErrNotFound
	}
	return err
}
