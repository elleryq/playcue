package identity

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/db"
)

// User 是一個使用者。密碼的雜湊不在這裡，只能透過 SetPassword 與 Authenticate 存取。
type User struct {
	ID           int64      `db:"id"`
	Username     string     `db:"username"`
	Email        string     `db:"email"`
	FirstName    string     `db:"first_name"`
	LastName     string     `db:"last_name"`
	IsSuperuser  bool       `db:"is_superuser"`
	LastLogin    *time.Time `db:"last_login"`
	Created      time.Time  `db:"created"`
	Modified     time.Time  `db:"modified"`
	CreatedByID  *int64     `db:"created_by_id"`
	ModifiedByID *int64     `db:"modified_by_id"`
}

const userColumns = "{t}.id, {t}.username, {t}.email, {t}.first_name, {t}.last_name, {t}.is_superuser, " +
	"{t}.last_login, {t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id"

// MsgUsernameTaken 是 Django 的 AbstractUser.username 的 unique 錯誤訊息。
const MsgUsernameTaken = "A user with that username already exists."

var userConstraints = constraintErrors{
	"users_username_key": func() *core.ValidationError {
		return core.FieldError("username", MsgUsernameTaken)
	},
}

// UsernameTaken 回傳帳號是否已被 id 以外的使用者使用（建立時 id 為 0）。給 API 在欄位驗證中檢查唯一性
// （DRF 的 UniqueValidator）；寫入時仍以 constraint 檢查，同時進行的寫入以它為準。不套用可見範圍，
// 與 DRF 相同：呼叫端要先確認 actor 能設定帳號，否則可以藉此列舉帳號。
func (s *Service) UsernameTaken(ctx context.Context, username string, id int64) (bool, error) {
	// 格式由 ValidateUser 檢查；這裡只避免 PostgreSQL 的 text 不接受的字串變成查詢錯誤，
	// 回傳 false 不代表帳號可以使用。
	if !validLookupName(username) {
		return false, nil
	}
	q := query.New(UserSchema)
	q.And(query.And(UserSchema.Eq("username", username), query.Not(UserSchema.Eq("id", id))))
	n, err := s.CountUsers(ctx, q)
	return n > 0, err
}

// ListUsers 回傳符合查詢（以 UserSchema 組成）的一頁使用者；limit 小於 0 表示不限制。
func (s *Service) ListUsers(ctx context.Context, q *query.Query, limit, offset int) ([]User, error) {
	return list[User](ctx, s.conn, UserSchema, q, userColumns, limit, offset)
}

// CountUsers 回傳符合查詢的使用者數。
func (s *Service) CountUsers(ctx context.Context, q *query.Query) (int64, error) {
	return count(ctx, s.conn, UserSchema, q)
}

// GetUser 以 id 查詢使用者；不存在時回傳 core.ErrNotFound。
func (s *Service) GetUser(ctx context.Context, id int64) (User, error) {
	return get[User](ctx, s.conn, UserSchema, userColumns, id)
}

// CreateUser 建立使用者。pw 為空字串時，使用者沒有可以使用的本地密碼
// （例如由外部驗證建立的使用者）。u 的 ID、LastLogin 與時間欄位會被忽略。
func (s *Service) CreateUser(ctx context.Context, actor *int64, u User, pw string) (User, error) {
	u.Username = NormalizeUsername(u.Username)
	if err := validateUser(&u); err != nil {
		return User{}, err
	}
	h, err := s.HashPassword(ctx, pw)
	if err != nil {
		return User{}, err
	}
	return s.CreateUserWithHash(ctx, actor, u, h)
}

// CreateUserWithHash 同 CreateUser，密碼是 HashPassword 先算好的雜湊，給在交易中建立使用者時
// 使用（雜湊在交易外計算）。h 是零值時回傳 ErrNoPasswordHash。orgs 是呼叫端接著在同一個交易中讓他加入的
// 組織，只寫入稽核紀錄，決定誰看得到。
func (s *Service) CreateUserWithHash(ctx context.Context, actor *int64, u User, h PasswordHash, orgs ...int64) (User, error) {
	u.Username = NormalizeUsername(u.Username)
	if err := validateUser(&u); err != nil {
		return User{}, err
	}
	if !h.ok {
		return User{}, ErrNoPasswordHash
	}
	var secrets []string
	if h.hash != nil {
		secrets = []string{fieldPassword}
	}
	var out User
	err := s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		row, err := s.q.CreateUser(ctx, db.CreateUserParams{
			Username: u.Username, Email: u.Email, FirstName: u.FirstName, LastName: u.LastName,
			Password: h.hash, IsSuperuser: u.IsSuperuser, ActorID: actor,
		})
		if err != nil {
			return constraintError(err, userConstraints)
		}
		out = User(row)
		return recordUser(ctx, tx, actor, audit.Create, out, userAudit.Values(out, secrets...), orgs...)
	})
	return out, err
}

// UpdateUser 以 u 的內容更新 id 為 u.ID 的使用者（username、email、first_name、
// last_name、is_superuser），回傳更新後的使用者。不存在時回傳 core.ErrNotFound。
// 只驗證與目前的值不同的欄位（#68）：與現值相同的欄位即使不合法也不檢查。照 DRF 驗證送出的
// 欄位（包括送出與現值相同的不合法值）由呼叫端負責，API 層以 ValidateUser 檢查。
func (s *Service) UpdateUser(ctx context.Context, actor *int64, u User) (User, error) {
	return s.writeUser(ctx, actor, u.ID, &u, nil)
}

// UpdateUserWithHash 同 UpdateUser，同時把密碼設為 h（HashPassword 的結果）。同一個請求修改欄位與密碼時
// 使用，只產生一筆稽核紀錄。h 是零值時回傳 ErrNoPasswordHash。
func (s *Service) UpdateUserWithHash(ctx context.Context, actor *int64, u User, h PasswordHash) (User, error) {
	return s.writeUser(ctx, actor, u.ID, &u, &h)
}

// writeUser 在交易中鎖住使用者，寫入欄位（u 不是 nil 時）與密碼（h 不是 nil 時），並記錄有改變的欄位。
func (s *Service) writeUser(ctx context.Context, actor *int64, id int64, u *User, h *PasswordHash) (User, error) {
	if h != nil && !h.ok {
		return User{}, ErrNoPasswordHash
	}
	// actor 一起鎖住，見 LockUser。
	var also []int64
	if actor != nil {
		also = append(also, *actor)
	}
	var out User
	err := s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		cur, err := s.LockUser(ctx, id, also...)
		if err != nil {
			return err
		}
		out = cur
		if u != nil {
			// 只在帳號有修改時正規化：資料庫中沒有正規化的帳號（舊版或升級期間寫入）在修改其他欄位時保持原樣。
			if u.Username != cur.Username {
				u.Username = NormalizeUsername(u.Username)
			}
			if err := validateUserChanges(&cur, u); err != nil {
				return err
			}
			row, err := s.q.UpdateUser(ctx, db.UpdateUserParams{
				ID: id, Username: u.Username, Email: u.Email, FirstName: u.FirstName, LastName: u.LastName,
				IsSuperuser: u.IsSuperuser, ActorID: actor,
			})
			if err != nil {
				return constraintError(notFound(err), userConstraints)
			}
			out = User(row)
		}
		var secrets []string
		if h != nil {
			changed, err := s.writePassword(ctx, actor, id, *h)
			if err != nil {
				return err
			}
			if changed {
				secrets = []string{fieldPassword}
			}
		}
		changes := userAudit.Diff(cur, out, secrets...)
		if len(changes) == 0 {
			return nil
		}
		return recordUser(ctx, tx, actor, audit.Update, out, changes)
	})
	return out, err
}

// writePassword 寫入密碼，回傳是否有改變：移除密碼而原本就沒有時沒有改變。使用者必須已經鎖住。
func (s *Service) writePassword(ctx context.Context, actor *int64, id int64, h PasswordHash) (bool, error) {
	changed := h.hash != nil
	if !changed {
		var err error
		if changed, err = s.q.UserHasPassword(ctx, id); err != nil {
			return false, notFound(err)
		}
	}
	_, err := s.q.SetUserPassword(ctx, db.SetUserPasswordParams{ID: id, Password: h.hash, ActorID: actor})
	return changed, constraintError(err, nil)
}

// SetPassword 設定使用者的本地密碼；pw 為空字串時移除本地密碼，之後不能以本地密碼登入。
func (s *Service) SetPassword(ctx context.Context, actor *int64, id int64, pw string) error {
	h, err := s.HashPassword(ctx, pw)
	if err != nil {
		return err
	}
	return s.SetPasswordHash(ctx, actor, id, h)
}

// PasswordHash 是 HashPassword 算好的密碼雜湊，交給 CreateUserWithHash、UpdateUserWithHash 或 SetPasswordHash。
// 零值不是有效的雜湊（不代表「沒有本地密碼」）。
type PasswordHash struct {
	hash *string
	ok   bool
}

// ErrNoPasswordHash 表示傳入的是 PasswordHash 的零值，是程式錯誤。
var ErrNoPasswordHash = errors.New("identity: PasswordHash is not from HashPassword")

// HashPassword 計算密碼的雜湊；pw 為空字串表示沒有本地密碼。雜湊會等待記憶體的 semaphore
// 並花費數十毫秒，在交易中修改密碼時先在交易外算好，避免占住連線與資料列的鎖。
func (s *Service) HashPassword(ctx context.Context, pw string) (PasswordHash, error) {
	h, err := s.hash(ctx, pw)
	if err != nil {
		return PasswordHash{}, err
	}
	return PasswordHash{hash: h, ok: true}, nil
}

// SetPasswordHash 以 HashPassword 的結果設定使用者的本地密碼。h 是零值時回傳
// ErrNoPasswordHash，不會清除密碼。
func (s *Service) SetPasswordHash(ctx context.Context, actor *int64, id int64, h PasswordHash) error {
	_, err := s.writeUser(ctx, actor, id, nil, &h)
	return err
}

// LockUser 在交易中（以 WithTx 取得的 Service）鎖住使用者並回傳最新的內容，直到交易結束；
// 不存在時回傳 core.ErrNotFound。鎖住期間，其他交易對這個使用者的修改、刪除與新增角色指派
// 都要等待，給先檢查權限再寫入的操作使用。
//
// also 是同時要鎖住的其他使用者，例如寫入 modified_by 的 actor：寫入時外鍵檢查要對 actor
// 取 KEY SHARE，與 FOR UPDATE 互斥；兩個使用者同時互相修改時，各自先鎖住對方、再等自己那一列
// 會 deadlock。所以一律依 id 的順序一次鎖住。also 中不存在的使用者略過。
func (s *Service) LockUser(ctx context.Context, id int64, also ...int64) (User, error) {
	ids, err := s.q.LockUsers(ctx, append([]int64{id}, also...))
	if err != nil {
		return User{}, err
	}
	if !slices.Contains(ids, id) {
		return User{}, core.ErrNotFound
	}
	return s.GetUser(ctx, id)
}

// ShareLockUser 在交易中（以 WithTx 取得的 Service）以 FOR SHARE 鎖住使用者並回傳最新的內容，
// 直到交易結束；不存在時回傳 core.ErrNotFound。鎖住期間其他交易不能修改或刪除這個使用者，
// 但可以以他為 created_by／modified_by。給以 actor 身分建立物件前重新檢查 actor 的權限使用。
func (s *Service) ShareLockUser(ctx context.Context, id int64) (User, error) {
	if _, err := s.q.ShareLockUser(ctx, id); err != nil {
		return User{}, notFound(err)
	}
	return s.GetUser(ctx, id)
}

// DeleteUser 刪除使用者。不存在時回傳 core.ErrNotFound。
func (s *Service) DeleteUser(ctx context.Context, actor *int64, id int64) error {
	return s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		u, err := s.LockUser(ctx, id)
		if err != nil {
			return err
		}
		// 在刪除之前記錄：刪除之後就查不到他所屬的組織，他是操作者時也查不到帳號。
		if err := recordUser(ctx, tx, actor, audit.Delete, u, userAudit.Values(u)); err != nil {
			return err
		}
		return affected(s.q.DeleteUser(ctx, id))
	})
}

// Authenticate 以帳號與本地密碼驗證使用者，成功時回傳使用者。帳號不存在、沒有本地密碼、
// 雜湊格式錯誤或密碼錯誤時回傳 ErrInvalidCredentials，這幾種情況花費的時間相近。
// 計算期間 ctx 被取消時回傳 ctx 的錯誤，不是 ErrInvalidCredentials。
//
// 雜湊的參數與目前的不同時，以這次的密碼重新雜湊並寫回（ADR 0023）。
// 不更新 last_login，由呼叫端（例如 session 登入）以 RecordLogin 決定。
func (s *Service) Authenticate(ctx context.Context, username, pw string) (User, error) {
	u, _, err := s.AuthenticateVersion(ctx, username, pw)
	return u, err
}

// AuthenticateVersion 同 Authenticate，另外回傳驗證通過的密碼的版本（每次修改密碼加 1）。寫入前由
// auth.Recheck 或 auth.Sessions.Login 比對，確認密碼在這之間沒有被修改（ADR 0032）。
func (s *Service) AuthenticateVersion(ctx context.Context, username, pw string) (User, int64, error) {
	var row db.GetUserPasswordRow
	err := pgx.ErrNoRows
	// PostgreSQL 的 text 不接受 NUL 與不合法的 UTF-8，查詢會失敗；這種帳號一定不存在，
	// 與不存在的帳號同樣處理，不讓任意輸入變成 500。
	if validLookupName(username) {
		row, err = s.q.GetUserPassword(ctx, username)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return User{}, 0, err
	}
	if err != nil || row.Password == nil {
		return User{}, 0, s.reject(ctx, pw)
	}

	ok, err := s.hasher.Verify(ctx, pw, *row.Password)
	if errors.Is(err, password.ErrMalformed) {
		// Basic 驗證每個請求都會走到這裡，同一筆雜湊只記一次，避免被拿來灌 log。
		if prev, loaded := s.malformed.Swap(row.ID, *row.Password); !loaded || prev != *row.Password {
			s.logger.ErrorContext(ctx, "stored password hash is malformed", "user_id", row.ID)
		}
		// 格式錯誤時 Verify 不做計算，回應會明顯比較快（#85）。
		return User{}, 0, s.reject(ctx, pw)
	}
	if err != nil {
		return User{}, 0, err
	}
	if !ok {
		return User{}, 0, ErrInvalidCredentials
	}
	if s.hasher.NeedsRehash(*row.Password) {
		s.rehash(ctx, row.ID, *row.Password, pw)
	}
	u, err := s.GetUser(ctx, row.ID)
	if errors.Is(err, core.ErrNotFound) {
		// 驗證之後被刪除。
		return User{}, 0, ErrInvalidCredentials
	}
	return u, row.PasswordVersion, err
}

// reject 在沒有可驗證的密碼時，以防時間差的雜湊做一次 Verify，消耗與驗證密碼相同的時間
// （ADR 0023），再回傳 ErrInvalidCredentials；ctx 取消時回傳 ctx 的錯誤。
//
// 存下的雜湊參數與目前的不同時，驗證的時間仍與這裡不同，不另外處理（#85）：調整參數之後，
// 較弱的雜湊在使用者再次登入（重新雜湊）時消失；滾動升級時舊版本會讀到新版本寫入的較強
// 雜湊，版本回退後也會留到參數再調回來（NeedsRehash 只看較弱）。只透露帳號存在且雜湊與
// 目前的參數不同；要消除就得對不存在的帳號模擬各種參數，做不到。
func (s *Service) reject(ctx context.Context, pw string) error {
	if _, err := s.hasher.Verify(ctx, pw, s.dummy); err != nil {
		return err
	}
	return ErrInvalidCredentials
}

// validLookupName 回傳 name 是否能當作 PostgreSQL 的 text 參數（合法的 UTF-8、不含 NUL）。
func validLookupName(name string) bool {
	return utf8.ValidString(name) && !strings.ContainsRune(name, 0)
}

// rehash 以目前的參數重新雜湊密碼並寫回；失敗只記錄，不影響登入。
// 同時有其他請求已經寫回（或改了密碼）時，條件不符，不會寫入。
func (s *Service) rehash(ctx context.Context, id int64, old, pw string) {
	var n int64
	hash, err := s.hasher.Hash(ctx, pw)
	if err == nil {
		n, err = s.q.RehashUserPassword(ctx, db.RehashUserPasswordParams{ID: id, OldPassword: &old, NewPassword: &hash})
	}
	if err != nil {
		s.logger.WarnContext(ctx, "rehash password", "user_id", id, "error", err)
		return
	}
	if n > 0 {
		s.logger.InfoContext(ctx, "rehashed password with current parameters", "user_id", id)
	}
}

// RecordLogin 把使用者的 last_login 設為現在。不存在時回傳 core.ErrNotFound。
func (s *Service) RecordLogin(ctx context.Context, id int64) error {
	return affected(s.q.UpdateUserLastLogin(ctx, id))
}

// hash 回傳密碼的雜湊；空字串表示沒有本地密碼，回傳 nil。
func (s *Service) hash(ctx context.Context, pw string) (*string, error) {
	if pw == "" {
		return nil, nil
	}
	h, err := s.hasher.Hash(ctx, pw)
	if err != nil {
		return nil, err
	}
	return &h, nil
}
