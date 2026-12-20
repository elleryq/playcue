package auth

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/store/db"
)

// Recheck 在交易 tx 中確認 id 的憑證還有效，給建立 token、修改使用者等寫入在寫入前呼叫（ADR 0032）。
// 驗證在讀取請求內容之前，這之間密碼可能被重設、token 或 session 可能被撤銷；不檢查的話，卡住的請求
// 可以在撤銷之後取得新的憑證。
//
// 呼叫前要在同一個交易中以 FOR SHARE 以上鎖住使用者，等修改密碼的交易結束，而且之後不會再改變。
// session 與 token 要還沒有過期，鎖到交易結束：撤銷要等寫入完成，撤銷之後看得到寫入的結果。token 以
// FOR SHARE 鎖住，scope 在交易結束前不會改變，而且要包含 write（呼叫端都是寫入）。
// 鎖的順序是使用者、session 或 token，與修改密碼時刪除它們相同。
//
// 憑證已經無效時回傳 core.ErrUnknownActor：與操作期間使用者被刪除相同，回 401。id 為 nil 或不是
// 請求的驗證（例如系統）時不檢查。
func Recheck(ctx context.Context, tx pgx.Tx, id *Identity) error {
	if id == nil {
		return nil
	}
	q := db.New(tx)
	var err error
	switch id.Method {
	case MethodSession:
		_, err = q.LockSession(ctx, keyHash(id.Session.Token))
	case MethodToken:
		var scope string
		scope, err = q.LockToken(ctx, id.Token.ID)
		if err == nil && !slices.Contains(strings.Fields(scope), ScopeWrite) {
			return core.ErrUnknownActor // 驗證之後被改成 read
		}
	case MethodBasic:
		var same bool
		same, err = samePassword(ctx, q, id.User.ID, id.PasswordVersion)
		if err == nil && !same {
			return core.ErrUnknownActor
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrUnknownActor
	}
	return err
}

// samePassword 回傳使用者密碼的版本是否仍是 version（identity.AuthenticateVersion 的結果）；使用者不存在時
// 為 false。使用者要在同一個交易中先以另一個 statement 鎖住，讀到的才是修改密碼的交易結束後的值。
func samePassword(ctx context.Context, q *db.Queries, userID, version int64) (bool, error) {
	v, err := q.GetUserPasswordVersion(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && v == version, err
}
