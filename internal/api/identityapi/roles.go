package identityapi

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// SetTeamGrant 指派（on 為 true）或撤銷團隊的角色，其他同 SetGrant。對象不是使用者，只需要鎖住 actor。
func (s *Service) SetTeamGrant(ctx context.Context, rb *rbac.Service, teamID int64, g Grant, on bool, check CreateCheck) (rbac.TeamAssignment, error) {
	var out rbac.TeamAssignment
	err := s.WithActor(ctx, rb, check, func(rb *rbac.Service) error {
		var err error
		if on {
			out, err = rb.AssignTeam(ctx, ActorID(ctx), g.Role.ID, teamID, g.ObjectID)
			return err
		}
		err = rb.UnassignTeam(ctx, g.Role.ID, teamID, g.ObjectID)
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
	id := CurrentUser(ctx).ID
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		actor, err := s.Users.WithTx(tx).ShareLockUser(ctx, id)
		if errors.Is(err, core.ErrNotFound) {
			return identity.ErrUnknownActor
		}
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
