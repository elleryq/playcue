package identityapi

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// OrganizationChanges 是請求要修改的組織欄位；nil 表示沒有修改，保留原本的值。
type OrganizationChanges struct {
	Name, Description *string
	MaxHosts          *int32
	// DefaultEnvironment 是 nil 時不修改，指向 nil 時清除。
	DefaultEnvironment **int64
}

// Apply 回傳套用變更後的 o。
func (c OrganizationChanges) Apply(o identity.Organization) identity.Organization {
	setIf(&o.Name, c.Name)
	setIf(&o.Description, c.Description)
	setIf(&o.MaxHosts, c.MaxHosts)
	setIf(&o.DefaultEnvironmentID, c.DefaultEnvironment)
	return o
}

// TeamChanges 是請求要修改的團隊欄位；nil 表示沒有修改，保留原本的值。
type TeamChanges struct {
	Name, Description *string
	OrganizationID    *int64
}

// Apply 回傳套用變更後的 t。
func (c TeamChanges) Apply(t identity.Team) identity.Team {
	setIf(&t.Name, c.Name)
	setIf(&t.Description, c.Description)
	setIf(&t.OrganizationID, c.OrganizationID)
	return t
}

// ObjectCheck 在交易中以鎖住後的 actor 與物件最新的內容 cur 重新檢查修改的權限；rb 是交易中的 rbac。
type ObjectCheck[T any] func(ctx context.Context, rb *rbac.Service, actor identity.User, cur T) error

// UpdateOrganization 對 id 的組織套用 c：在交易中鎖住組織與 actor，以最新的內容呼叫 check 後寫入，
// 不會蓋掉同時進行的其他修改。組織不存在時回傳 core.ErrNotFound。rb 必須已經 PinSettings。
//
// 鎖的順序是物件、使用者（ADR 0031），與 SetGrants 相同。
func (s *Service) UpdateOrganization(ctx context.Context, rb *rbac.Service, id int64, c OrganizationChanges, check ObjectCheck[identity.Organization]) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		cur, err := ids.LockOrganization(ctx, id)
		if err != nil {
			return err
		}
		if c.DefaultEnvironment != nil {
			if err := ids.ShareDefaultEnvironment(ctx, *c.DefaultEnvironment); err != nil {
				return err
			}
		}
		actor, err := s.shareActor(ctx, tx)
		if err != nil {
			return err
		}
		if err := check(ctx, rb.WithTx(tx), actor, cur); err != nil {
			return err
		}
		_, err = ids.UpdateOrganization(ctx, ActorID(ctx), c.Apply(cur))
		return err
	})
}

// UpdateTeam 對 id 的團隊套用 c，其他同 UpdateOrganization。c 指定的組織先於團隊鎖住（identity.LockTeam）。
func (s *Service) UpdateTeam(ctx context.Context, rb *rbac.Service, id int64, c TeamChanges, check ObjectCheck[identity.Team]) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		cur, err := ids.LockTeam(ctx, id, c.OrganizationID)
		if err != nil {
			return err
		}
		actor, err := s.shareActor(ctx, tx)
		if err != nil {
			return err
		}
		if err := check(ctx, rb.WithTx(tx), actor, cur); err != nil {
			return err
		}
		_, err = ids.UpdateTeam(ctx, ActorID(ctx), c.Apply(cur))
		return err
	})
}

// setIf 在 v 不是 nil 時把 *dst 設為 *v。
func setIf[T any](dst, v *T) {
	if v != nil {
		*dst = *v
	}
}
