package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// user 是列表中的使用者、它的共同欄位與計算的欄位。
type user struct {
	identity.User
	common
	auditor bool
}

type userSummaryFields struct {
	ModifiedBy *userSummary `json:"modified_by,omitempty"`
	CreatedBy  *userSummary `json:"created_by,omitempty"`
}

type userJSON struct {
	ID                int64             `json:"id"`
	URL               string            `json:"url"`
	Related           map[string]string `json:"related"`
	SummaryFields     userSummaryFields `json:"summary_fields"`
	Created           time.Time         `json:"created"`
	CreatedBy         *int64            `json:"created_by"`
	Modified          time.Time         `json:"modified"`
	ModifiedBy        *int64            `json:"modified_by"`
	Username          string            `json:"username"`
	Email             string            `json:"email"`
	FirstName         string            `json:"first_name"`
	LastName          string            `json:"last_name"`
	LastLogin         *time.Time        `json:"last_login"`
	IsSuperuser       bool              `json:"is_superuser"`
	IsPlatformAuditor bool              `json:"is_platform_auditor"`
	Managed           bool              `json:"managed"`
}

// django-ansible-base 的 serializer 對使用者欄位的限制（PermissionDenied，回 403）。
const (
	msgCannotDeleteSelf     = "You can't delete yourself"
	msgEmailAdminOnly       = "Email updates are restricted to administrators."
	msgUsernameAdminOnly    = "Username updates are restricted to administrators."
	usernameHelp            = "Required. 150 characters or fewer. Letters, digits and @/./+/-/_ only."
	superuserHelp           = "Designates that this user has all permissions without explicitly assigning them."
	maxUsername, maxName    = 150, 150
	maxEmail, maxPassword   = 254, 128
	msgManagedUserHelp      = "Indicates if this user is managed by the system. It cannot be modified once created."
	msgPlatformAuditorLabel = "Is platform auditor"
)

func userFields() []render.Field {
	f := func(name string, info render.FieldInfo) render.Field { return render.Field{Name: name, Info: info} }
	return append(commonFields(),
		f("username", render.FieldInfo{Type: "string", Required: true, Label: "Username", HelpText: usernameHelp, MaxLength: new(maxUsername)}),
		f("email", render.FieldInfo{Type: "email", Label: "Email address", MaxLength: new(maxEmail)}),
		f("first_name", render.FieldInfo{Type: "string", Label: "First name", MaxLength: new(maxName)}),
		f("last_name", render.FieldInfo{Type: "string", Label: "Last name", MaxLength: new(maxName)}),
		f("last_login", render.FieldInfo{Type: "datetime", ReadOnly: true, Label: "Last login"}),
		f("password", render.FieldInfo{Type: "string", WriteOnly: true, Label: "Password", MaxLength: new(maxPassword)}),
		f("is_superuser", render.FieldInfo{Type: "boolean", Label: "Superuser status", HelpText: superuserHelp}),
		f("is_platform_auditor", render.FieldInfo{Type: "boolean", ReadOnly: true, Label: msgPlatformAuditorLabel}),
		f("managed", render.FieldInfo{Type: "boolean", ReadOnly: true, Label: "Managed", HelpText: msgManagedUserHelp}),
	)
}

func (s *Server) users() *resource.Resource[user] {
	return &resource.Resource[user]{
		ListName: "User List", DetailName: "User Detail", Path: "users",
		Schema:   identity.UserSchema,
		Fields:   userFields(),
		NamedURL: [][]string{{"username"}},
		List:     s.listUsers,
		Count:    s.Users.CountUsers,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.VisibleUsers(ctx, currentUser(ctx))
		},
		ID:     func(u user) int64 { return u.ID },
		Render: renderUser,
		Create: s.createUser,
		Update: s.updateUser,
		Delete: s.deleteUser,
		CanCreate: func(ctx context.Context) (bool, error) {
			return s.RBAC.CanAddUser(ctx, currentUser(ctx))
		},
		CanUpdate: func(ctx context.Context, u user) (bool, error) {
			return s.RBAC.CanChangeUser(ctx, currentUser(ctx), u.User)
		},
	}
}

func (s *Server) listUsers(ctx context.Context, q *query.Query, limit, offset int) ([]user, error) {
	items, err := s.Users.ListUsers(ctx, q, limit, offset)
	if err != nil {
		return nil, err
	}
	cs, err := s.withCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(items))
	for i, u := range items {
		ids[i] = u.ID
	}
	auditors, err := s.RBAC.PlatformAuditors(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]user, len(items))
	for i := range items {
		out[i] = user{items[i], cs[i], auditors[items[i].ID]}
	}
	return out, nil
}

func renderUser(c *resource.Context, u user) any {
	return userJSON{
		ID: u.ID, URL: c.URL("users", u.ID),
		Related:       relatedLinks(c, u.CreatedByID, u.ModifiedByID, nil),
		SummaryFields: userSummaryFields{ModifiedBy: u.modifiedBy, CreatedBy: u.createdBy},
		Created:       u.Created, CreatedBy: u.CreatedByID, Modified: u.Modified, ModifiedBy: u.ModifiedByID,
		Username: u.Username, Email: u.Email, FirstName: u.FirstName, LastName: u.LastName, LastLogin: u.LastLogin,
		IsSuperuser: u.IsSuperuser, IsPlatformAuditor: u.auditor,
	}
}

// userChanges 是請求內容中出現的使用者欄位；nil 表示沒有出現，保留原本的值。
type userChanges struct {
	username, email, firstName, lastName *string
	isSuperuser                          *bool
	password                             *string
}

// apply 回傳套用變更後的 u。
func (c userChanges) apply(u identity.User) identity.User {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	set(&u.Username, c.username)
	set(&u.Email, c.email)
	set(&u.FirstName, c.firstName)
	set(&u.LastName, c.lastName)
	if c.isSuperuser != nil {
		u.IsSuperuser = *c.isSuperuser
	}
	return u
}

// userInput 從請求內容取出使用者的欄位，並依 DRF serializer 的順序檢查欄位層級的權限
// （checkFields）。target 為 nil 表示建立。
//
// DRF 依欄位順序驗證：欄位本身的錯誤（必填、長度、格式）先累積，欄位的 validate_<field> 丟出
// PermissionDenied 時立即回 403，不論其他欄位是否有錯；欄位本身不合法時不會呼叫
// validate_<field>，也就不會因為這個欄位回 403。帳號與 email 的格式在這裡以 identity 寫入時
// 的規則先檢查，與其他欄位錯誤一起回傳。帳號的唯一性仍在寫入時才檢查：非管理者把帳號改成
// 已存在的帳號時回 403，DRF 則是 400（UniqueValidator 屬於欄位驗證）。
func userInput(ctx context.Context, rb *rbac.Service, actor identity.User, target *identity.User, p *resource.Payload) (userChanges, error) {
	var c userChanges
	str := func(name string, f resource.StringField) *string {
		if v, ok := p.String(name, f); ok {
			return &v
		}
		return nil
	}
	c.username = str("username", resource.StringField{Required: true, MaxLength: maxUsername})
	c.email = str("email", resource.StringField{AllowBlank: true, MaxLength: maxEmail})
	c.firstName = str("first_name", resource.StringField{AllowBlank: true, MaxLength: maxName})
	c.lastName = str("last_name", resource.StringField{AllowBlank: true, MaxLength: maxName})
	c.password = str("password", resource.StringField{MaxLength: maxPassword, KeepWhitespace: true})
	if v, ok := p.Bool("is_superuser", resource.BoolField{}); ok {
		c.isSuperuser = &v
	}

	var base identity.User
	if target != nil {
		base = *target
	}
	errs := identity.ValidateUser(c.apply(base))
	valid := c // 只含本身合法的欄位，給 checkFields 使用
	for _, f := range []struct {
		name  string
		value **string
	}{
		{"username", &valid.username}, {"email", &valid.email},
		{"first_name", &valid.firstName}, {"last_name", &valid.lastName},
	} {
		if *f.value == nil || len(errs[f.name]) == 0 {
			continue
		}
		for _, msg := range errs[f.name] {
			p.AddError(f.name, msg)
		}
		*f.value = nil
	}
	if err := checkFields(ctx, rb, actor, target, valid); err != nil {
		return c, err
	}
	return c, p.Err()
}

// createUser 建立使用者。與 updateUser 相同，先以驗證當下的 actor 檢查（沒有權限時不必計算密碼
// 雜湊），再於交易中以 FOR SHARE 鎖住 actor、以最新的內容重新檢查 CanAddUser 與 is_superuser
// 後寫入：擋住 actor 在這段期間被取消 superuser 後仍建立 superuser。FOR SHARE 與寫入
// created_by 時外鍵的 KEY SHARE 相容。
func (s *Server) createUser(ctx context.Context, p *resource.Payload) (user, error) {
	actor := currentUser(ctx)
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return user{}, err
	}
	if err := canAdd(ctx, rb, actor, userChanges{}); err != nil {
		return user{}, err
	}
	c, err := userInput(ctx, rb, actor, nil, p)
	if err != nil {
		return user{}, err
	}
	hash, err := s.Users.HashPassword(ctx, deref(c.password))
	if err != nil {
		return user{}, err
	}
	var created identity.User
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		actor, err := ids.ShareLockUser(ctx, actor.ID)
		if errors.Is(err, core.ErrNotFound) {
			return identity.ErrUnknownActor
		}
		if err != nil {
			return err
		}
		if err := canAdd(ctx, rb.WithTx(tx), actor, c); err != nil {
			return err
		}
		created, err = ids.CreateUserWithHash(ctx, actorID(ctx), c.apply(identity.User{}), hash)
		return err
	})
	if err != nil {
		return user{}, err
	}
	return reload(ctx, s.users(), created.ID)
}

// canAdd 檢查 actor 能不能建立 c 描述的使用者：CanAddUser，再檢查欄位（checkFields）。
func canAdd(ctx context.Context, rb *rbac.Service, actor identity.User, c userChanges) error {
	ok, err := rb.CanAddUser(ctx, actor)
	if err != nil {
		return err
	}
	if !ok {
		return resource.ErrPermissionDenied
	}
	return checkFields(ctx, rb, actor, nil, c)
}

// canChange 檢查 actor 能不能修改 target；不能時回傳 ErrPermissionDenied。
func canChange(ctx context.Context, rb *rbac.Service, actor, target identity.User) error {
	ok, err := rb.CanChangeUser(ctx, actor, target)
	if err != nil {
		return err
	}
	if !ok {
		return resource.ErrPermissionDenied
	}
	return nil
}

// canApply 檢查 actor 能不能對 target 套用 c：CanChangeUser，再檢查欄位（checkFields）。
// 交易中以鎖住後的 actor 與 target 再檢查一次，擋住 actor 在這段期間被取消 superuser 後
// 把自己或別人升為 superuser 等變更。
func canApply(ctx context.Context, rb *rbac.Service, actor, target identity.User, c userChanges) error {
	if err := canChange(ctx, rb, actor, target); err != nil {
		return err
	}
	return checkFields(ctx, rb, actor, &target, c)
}

// checkFields 依 serializer 的欄位順序（username、email、is_superuser）檢查只有特定使用者能
// 設定的欄位，回傳第一個 403：
//   - username、email：DAB 的 UsernameAdminOnlyMixin、EmailAdminOnlyMixin，只有管理者能修改
//     （不含修改自己）；建立（target 為 nil）時不檢查。
//   - is_superuser：DAB 的 validate_is_superuser，只有 superuser 能設為 true。
func checkFields(ctx context.Context, rb *rbac.Service, actor identity.User, target *identity.User, c userChanges) error {
	if target != nil {
		u := c.apply(*target)
		if u.Username != target.Username || u.Email != target.Email {
			admin, err := rb.CanAdministerUser(ctx, actor, *target)
			switch {
			case err != nil:
				return err
			case admin:
			case u.Username != target.Username:
				return &resource.PermissionError{Detail: msgUsernameAdminOnly}
			default:
				return &resource.PermissionError{Detail: msgEmailAdminOnly}
			}
		}
	}
	if c.isSuperuser != nil && *c.isSuperuser && !actor.IsSuperuser {
		return resource.ErrPermissionDenied
	}
	return nil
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

// updateUser 修改使用者。權限先以讀取到的 cur 檢查（沒有權限時不必計算密碼雜湊），再於交易中
// 鎖住使用者、以最新的內容重新檢查並寫入，避免檢查與寫入之間被修改（例如被升為 superuser
// 或取得新的角色，ADR 0027）。修改密碼時，同一個交易中刪除使用者其他的 session（ADR 0026）。
//
// 權限計算的設定在交易外讀好（rbac.PinSettings），交易中不再向連線池要連線。
//
// 鎖只擋住對 target 與 actor 這兩列的修改與新增指派給他們的角色。以下的變更不會被擋下，
// 在檢查與寫入之間發生時以檢查時的權限為準（時間窗很小，ADR 0027 的後果另外列出團隊的指派）：
//   - target 所屬團隊的角色指派（role_team_assignments）。
//   - 以 UpdateRoleDefinition 替 target 或 actor 持有的角色修改 permission。
//   - actor 自己的指派被撤銷。
//   - 權限計算的設定（MANAGE_ORGANIZATION_AUTH 等）被修改：以交易前讀到的值為準，
//     等鎖的時間沒有上限，時間窗可能比其他項目長。
func (s *Server) updateUser(ctx context.Context, cur user, p *resource.Payload) (user, error) {
	actor := currentUser(ctx)
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return user{}, err
	}
	if err := canChange(ctx, rb, actor, cur.User); err != nil {
		return user{}, err
	}
	c, err := userInput(ctx, rb, actor, &cur.User, p)
	if err != nil {
		return user{}, err
	}
	var hash identity.PasswordHash
	if c.password != nil {
		// argon2 在交易外計算，不在等待 semaphore 時占住連線與資料列的鎖。
		if hash, err = s.Users.HashPassword(ctx, *c.password); err != nil {
			return user{}, err
		}
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		target, actor, err := lockUsers(ctx, ids, cur.ID, actor)
		if err != nil {
			return err
		}
		if err := canApply(ctx, rb.WithTx(tx), actor, target, c); err != nil {
			return err
		}
		if _, err := ids.UpdateUser(ctx, actorID(ctx), c.apply(target)); err != nil {
			return err
		}
		if c.password == nil {
			return nil
		}
		if err := ids.SetPasswordHash(ctx, actorID(ctx), target.ID, hash); err != nil {
			return err
		}
		return s.logoutOtherSessions(ctx, s.Sessions.WithTx(tx), target.ID)
	})
	if err != nil {
		return user{}, err
	}
	return reload(ctx, s.users(), cur.ID)
}

// logoutOtherSessions 在修改密碼後刪除使用者的 session；修改自己的密碼時保留目前的 session
// （ADR 0026）。
func (s *Server) logoutOtherSessions(ctx context.Context, sessions *auth.Sessions, userID int64) error {
	var keep *auth.Session
	if id := auth.FromContext(ctx).Identity; id != nil && id.User.ID == userID {
		keep = id.Session
	}
	_, err := sessions.DeleteOtherUser(ctx, userID, keep)
	return err
}

// deleteUser 刪除使用者，與 updateUser 相同，在交易中鎖住 target 與 actor 後重新檢查權限。
func (s *Server) deleteUser(ctx context.Context, u user) error {
	actor := currentUser(ctx)
	if actor.ID == u.ID {
		return &resource.PermissionError{Detail: msgCannotDeleteSelf}
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := canChange(ctx, rb, actor, u.User); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		target, actor, err := lockUsers(ctx, ids, u.ID, actor)
		if err != nil {
			return err
		}
		if err := canChange(ctx, rb.WithTx(tx), actor, target); err != nil {
			return err
		}
		return ids.DeleteUser(ctx, target.ID)
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
