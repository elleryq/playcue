package identityapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// UserChanges 是請求要修改的使用者欄位；nil 表示沒有修改，保留原本的值。
type UserChanges struct {
	Username, Email, FirstName, LastName *string
	IsSuperuser                          *bool
	// Password 是新的密碼；空字串表示沒有本地密碼。
	Password *string
	// IsAuditor 是 Platform Auditor 的全域指派（controller API 的 is_system_auditor）。
	IsAuditor *bool
}

// Apply 回傳套用變更後的 u（不含密碼與 Platform Auditor，兩者另外寫入）。
func (c UserChanges) Apply(u identity.User) identity.User {
	setIf(&u.Username, c.Username)
	setIf(&u.Email, c.Email)
	setIf(&u.FirstName, c.FirstName)
	setIf(&u.LastName, c.LastName)
	setIf(&u.IsSuperuser, c.IsSuperuser)
	return u
}

// CreateCheck 在交易中以鎖住後的 actor 重新檢查建立使用者的權限；rb 是交易中的 rbac。
type CreateCheck func(ctx context.Context, rb *rbac.Service, actor identity.User) error

// UpdateCheck 在交易中以鎖住後的 actor 與 target 重新檢查修改或刪除的權限；rb 是交易中的 rbac。
type UpdateCheck func(ctx context.Context, rb *rbac.Service, actor, target identity.User) error

// Grant 是使用者在物件上的角色：controller API 的成員子端點對應到內建角色的指派（ADR 0029）。
type Grant struct {
	Role rbac.RoleDefinition
	// ObjectID 是角色適用的資源類型的物件；全域角色為 nil。
	ObjectID *int64
}

// CreateUser 建立 c 描述的使用者，回傳建立的使用者。grants 在同一個交易中指派給新的使用者，
// 指派的權限也由 check 檢查。
//
// 呼叫端先以驗證當下的 actor 檢查（沒有權限時不必計算密碼雜湊）。這裡在交易外計算雜湊，再於
// 交易中以 FOR SHARE 鎖住 actor、以最新的內容呼叫 check 後寫入：擋住 actor 在這段期間被取消
// superuser 後仍建立 superuser。FOR SHARE 與寫入 created_by 時外鍵的 KEY SHARE 相容。
// rb 必須已經 PinSettings。
func (s *Service) CreateUser(ctx context.Context, rb *rbac.Service, c UserChanges, check CreateCheck, grants ...Grant) (identity.User, error) {
	hash, err := s.Users.HashPassword(ctx, deref(c.Password))
	if err != nil {
		return identity.User{}, err
	}
	// 建立的紀錄寫入時還沒有指派角色，明確傳入將要加入的組織：管理者在他離開組織或被刪除之後，仍看得到
	// 是誰建立的。
	var orgs []int64
	for _, g := range grants {
		if g.ObjectID != nil && g.Role.ContentType != nil && *g.Role.ContentType == rbac.TypeOrganization && g.Role.HasPermission(rbac.MemberOrganization) {
			orgs = append(orgs, *g.ObjectID)
		}
	}
	var created identity.User
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		actor, err := s.shareActor(ctx, tx)
		if err != nil {
			return err
		}
		txRB := rb.WithTx(tx)
		if err := check(ctx, txRB, actor); err != nil {
			return err
		}
		created, err = ids.CreateUserWithHash(ctx, ActorID(ctx), c.Apply(identity.User{}), hash, orgs...)
		if err != nil {
			return err
		}
		if c.IsAuditor != nil && *c.IsAuditor {
			if err := txRB.SetPlatformAuditor(ctx, ActorID(ctx), created.ID, true); err != nil {
				return err
			}
		}
		for _, g := range grants {
			if _, err := txRB.AssignUser(ctx, ActorID(ctx), g.Role.ID, created.ID, g.ObjectID); err != nil {
				return err
			}
		}
		return nil
	})
	return created, err
}

// SetGrant 指派（on 為 true）或撤銷使用者 targetID 的角色；已經是要求的狀態時不做任何事。
// 指派時回傳新的或既有的指派。其他同 SetGrants。
func (s *Service) SetGrant(ctx context.Context, rb *rbac.Service, targetID int64, g Grant, on bool, check UpdateCheck) (rbac.UserAssignment, error) {
	out, err := s.SetGrants(ctx, rb, []int64{targetID}, g, on, check)
	if err != nil || len(out) == 0 {
		return rbac.UserAssignment{}, err
	}
	return out[0], nil
}

// UserGoneError 表示 SetGrants 的對象不存在，Is core.ErrNotFound。
type UserGoneError struct{ ID int64 }

func (e *UserGoneError) Error() string { return fmt.Sprintf("user %d not found", e.ID) }

// Is 讓呼叫端不在意是哪個使用者時以 core.ErrNotFound 判斷。
func (e *UserGoneError) Is(err error) bool { return err == core.ErrNotFound }

// SetGrants 在一個交易中對 targetIDs（沒有重複）的每個使用者指派（on 為 true）或撤銷角色，全部成功或
// 全部不變；已經是要求的狀態時略過。指派時依序回傳新的或既有的指派。
//
// 與 UpdateUser 相同，在交易中依 id 的順序鎖住所有的 target 與 actor 後，以最新的內容呼叫 check 再寫入：
// 同時指派給同一個使用者的請求依序檢查，插入指派時外鍵的 KEY SHARE 也不會與修改使用者互相等待
// （ADR 0029）。先檢查全部再寫入，結果不受順序影響，例如撤銷的對象包含 actor 自己。rb 必須已經
// PinSettings。
//
// 鎖的順序是物件、使用者、角色（ADR 0031）。先鎖住物件，刪除物件（trigger 刪除同一批指派）與修改物件的
// 名稱（鎖住物件後，modified_by 的外鍵要對使用者取 KEY SHARE）才不會與這裡互相等待。
//
// 使用者不存在時回傳 *UserGoneError；物件不存在時，指派與撤銷都是 object_id 的欄位錯誤，見 ParentGone。
func (s *Service) SetGrants(ctx context.Context, rb *rbac.Service, targetIDs []int64, g Grant, on bool, check UpdateCheck) ([]rbac.UserAssignment, error) {
	actorID := CurrentUser(ctx).ID
	var out []rbac.UserAssignment
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids, txRB := s.Users.WithTx(tx), rb.WithTx(tx)
		if g.Role.ContentType != nil && g.ObjectID != nil {
			if err := txRB.LockObject(ctx, rbac.Object{Type: *g.Role.ContentType, ID: *g.ObjectID}); err != nil {
				return err
			}
		}
		actor, err := ids.LockUser(ctx, actorID, targetIDs...)
		if errors.Is(err, core.ErrNotFound) {
			return identity.ErrUnknownActor
		}
		if err != nil {
			return err
		}
		if err := recheck(ctx, tx); err != nil {
			return err
		}
		for _, id := range targetIDs {
			target, err := ids.GetUser(ctx, id)
			if errors.Is(err, core.ErrNotFound) {
				return &UserGoneError{ID: id}
			}
			if err != nil {
				return err
			}
			if err := check(ctx, txRB, actor, target); err != nil {
				return err
			}
		}
		if on {
			out, err = txRB.AssignUsers(ctx, ActorID(ctx), g.Role.ID, targetIDs, g.ObjectID)
			return err
		}
		// 角色在讀取之後被刪除時，指派也已經刪除。
		if _, err := txRB.UnassignUsers(ctx, ActorID(ctx), g.Role.ID, targetIDs, g.ObjectID); err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateUser 對 id 為 targetID 的使用者套用 c。
//
// 呼叫端先以讀取到的內容檢查權限（沒有權限時不必計算密碼雜湊）。這裡在交易外計算雜湊（argon2
// 不在等待 semaphore 時占住連線與資料列的鎖），再於交易中鎖住使用者、以最新的內容呼叫 check
// 後寫入，避免檢查與寫入之間被修改（例如被升為 superuser 或取得新的角色，ADR 0027）。修改密碼時，
// 同一個交易中刪除使用者其他的 session（ADR 0026）；修改別人的密碼時也撤銷他所有的 token
// （ADR 0032）。rb 必須已經 PinSettings：權限計算的設定在
// 交易外讀好，交易中不再向連線池要連線。
//
// 鎖擋住對 target 與 actor 這兩列的修改、新增指派給他們的角色，以及以 SetGrant 撤銷他們的
// 角色。以下的變更不會被擋下，
// 在檢查與寫入之間發生時以檢查時的權限為準（時間窗很小，ADR 0027 的後果另外列出團隊的指派）：
//   - target 或 actor 所屬團隊的角色指派（role_team_assignments）。
//   - 以 UpdateRoleDefinition 替 target 或 actor 持有的角色修改 permission。
//   - 刪除 target 或 actor 有角色的組織、團隊（trigger 刪除指派），或把團隊移到其他組織。
//   - 權限計算的設定（MANAGE_ORGANIZATION_AUTH 等）被修改：以交易前讀到的值為準，
//     等鎖的時間沒有上限，時間窗可能比其他項目長。
func (s *Service) UpdateUser(ctx context.Context, rb *rbac.Service, targetID int64, c UserChanges, check UpdateCheck) error {
	actor := CurrentUser(ctx)
	var hash identity.PasswordHash
	if c.Password != nil {
		var err error
		if hash, err = s.Users.HashPassword(ctx, *c.Password); err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		target, actor, err := lockUsers(ctx, ids, targetID, actor)
		if err != nil {
			return err
		}
		if err := recheck(ctx, tx); err != nil {
			return err
		}
		txRB := rb.WithTx(tx)
		if err := check(ctx, txRB, actor, target); err != nil {
			return err
		}
		if c.Password == nil {
			_, err = ids.UpdateUser(ctx, ActorID(ctx), c.Apply(target))
		} else {
			_, err = ids.UpdateUserWithHash(ctx, ActorID(ctx), c.Apply(target), hash)
		}
		if err != nil {
			return err
		}
		if c.IsAuditor != nil {
			if err := txRB.SetPlatformAuditor(ctx, ActorID(ctx), target.ID, *c.IsAuditor); err != nil {
				return err
			}
		}
		if c.Password == nil {
			return nil
		}
		if err := logoutOtherSessions(ctx, s.Sessions.WithTx(tx), target.ID); err != nil {
			return err
		}
		if target.ID == actor.ID {
			return nil // 自己定期換密碼時，CI 等使用的 token 不受影響
		}
		_, err = s.Tokens.WithTx(tx).DeleteUser(ctx, ActorID(ctx), target.ID)
		return err
	})
}

// DeleteUser 刪除 id 為 targetID 的使用者。與 UpdateUser 相同，在交易中鎖住 target 與 actor 後
// 呼叫 check 重新檢查權限。接著鎖住相關的角色，避免與同時刪除角色的請求 deadlock（ADR 0030）。
func (s *Service) DeleteUser(ctx context.Context, rb *rbac.Service, targetID int64, check UpdateCheck) error {
	actor := CurrentUser(ctx)
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		target, actor, err := lockUsers(ctx, ids, targetID, actor)
		if err != nil {
			return err
		}
		if err := recheck(ctx, tx); err != nil {
			return err
		}
		txRB := rb.WithTx(tx)
		if err := check(ctx, txRB, actor, target); err != nil {
			return err
		}
		if err := txRB.LockUserRoles(ctx, target.ID); err != nil {
			return err
		}
		return ids.DeleteUser(ctx, ActorID(ctx), target.ID)
	})
}

// lockUsers 在交易中鎖住 target 與 actor，回傳兩者最新的內容。
//
// 依 id 的順序一起鎖住（identity.LockUser）：寫入 modified_by 時外鍵檢查要對 actor 取 KEY SHARE，
// 只鎖 target 時兩個使用者互相修改會 deadlock。actor 也以鎖住後的內容重新檢查權限，擋住請求
// 驗證之後 actor 被取消 superuser 等變更。鎖住期間 actor 自己的其他寫入（例如 RecordLogin、
// 以 actor 建立物件時 created_by 的 KEY SHARE）要等待，交易很短，可以接受。
// actor 已被刪除時回傳 identity.ErrUnknownActor。
func lockUsers(ctx context.Context, ids *identity.Service, targetID int64, actor identity.User) (target, fresh identity.User, err error) {
	if actor.ID == targetID {
		// 修改自己時 target 就是 actor：被刪除時與其他「actor 被刪除」的情況相同處理。
		target, err = ids.LockUser(ctx, targetID)
		if errors.Is(err, core.ErrNotFound) {
			err = identity.ErrUnknownActor
		}
		return target, target, err
	}
	if target, err = ids.LockUser(ctx, targetID, actor.ID); err != nil {
		return
	}
	fresh, err = ids.GetUser(ctx, actor.ID)
	if errors.Is(err, core.ErrNotFound) {
		err = identity.ErrUnknownActor
	}
	return target, fresh, err
}

// logoutOtherSessions 在修改密碼後刪除使用者的 session；修改自己的密碼時保留目前的 session
// （ADR 0026）。
func logoutOtherSessions(ctx context.Context, sessions *auth.Sessions, userID int64) error {
	var keep *auth.Session
	if id := auth.FromContext(ctx).Identity; id != nil && id.User.ID == userID {
		keep = id.Session
	}
	_, err := sessions.DeleteOtherUser(ctx, userID, keep)
	return err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
