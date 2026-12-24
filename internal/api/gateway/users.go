package gateway

import (
	"context"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// user 是列表中的使用者、它的共同欄位與計算的欄位。
type user struct {
	identity.User
	identityapi.Common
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
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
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
		Related: relatedLinks(c, u.CreatedByID, u.ModifiedByID, map[string]string{
			"activity_stream": activityLink(c, audit.TypeUser, u.ID),
			"personal_tokens": c.URL("users", u.ID, "personal_tokens"),
			"tokens":          c.URL("users", u.ID, "tokens"),
		}),
		SummaryFields: userSummaryFields{ModifiedBy: u.ModifiedBy, CreatedBy: u.CreatedBy},
		Created:       u.Created, CreatedBy: u.CreatedByID, Modified: u.Modified, ModifiedBy: u.ModifiedByID,
		Username: u.Username, Email: u.Email, FirstName: u.FirstName, LastName: u.LastName, LastLogin: u.LastLogin,
		IsSuperuser: u.IsSuperuser, IsPlatformAuditor: u.auditor,
	}
}

// userChanges 是請求內容中出現的使用者欄位；nil 表示沒有出現，保留原本的值。
type userChanges = identityapi.UserChanges

// userInput 從請求內容取出使用者的欄位，並依 DRF serializer 的順序檢查欄位層級的權限
// （checkFields）。target 為 nil 表示建立。
//
// DRF 依欄位順序驗證：欄位本身的錯誤（必填、長度、格式）先累積，欄位的 validate_<field> 丟出
// PermissionDenied 時立即回 403，不論其他欄位是否有錯；欄位本身不合法時不會呼叫
// validate_<field>，也就不會因為這個欄位回 403。帳號與 email 的格式在這裡以 identity 寫入時
// 的規則先檢查，與其他欄位錯誤一起回傳。帳號的唯一性（DRF 的 UniqueValidator，屬於欄位驗證）
// 也在這裡以 ids 查詢（只對能設定帳號的 actor，見 usernameTaken）：帳號已存在時與其他欄位錯誤
// 一起回 400，不檢查帳號的權限（#67）；寫入時仍以 constraint 檢查。
func userInput(ctx context.Context, ids *identity.Service, rb *rbac.Service, actor identity.User, target *identity.User, p *resource.Payload) (userChanges, error) {
	var c userChanges
	str := func(name string, f resource.StringField) *string {
		if v, ok := p.String(name, f); ok {
			return &v
		}
		return nil
	}
	c.Username = str("username", resource.StringField{Required: true, MaxLength: maxUsername})
	if c.Username != nil {
		// 驗證、唯一性與權限都以實際寫入的值比較（#31）。
		*c.Username = identity.NormalizeUsername(*c.Username)
	}
	c.Email = str("email", resource.StringField{AllowBlank: true, MaxLength: maxEmail})
	c.FirstName = str("first_name", resource.StringField{AllowBlank: true, MaxLength: maxName})
	c.LastName = str("last_name", resource.StringField{AllowBlank: true, MaxLength: maxName})
	c.Password = str("password", resource.StringField{MaxLength: maxPassword, KeepWhitespace: true})
	if v, ok := p.Bool("is_superuser", resource.BoolField{}); ok {
		c.IsSuperuser = &v
	}

	var base identity.User
	if target != nil {
		base = *target
	}
	errs := identity.ValidateUser(c.Apply(base))
	valid := c // 只含本身合法的欄位，給 checkFields 使用
	for _, f := range []struct {
		name  string
		value **string
	}{
		{"username", &valid.Username}, {"email", &valid.Email},
		{"first_name", &valid.FirstName}, {"last_name", &valid.LastName},
	} {
		if *f.value == nil || len(errs[f.name]) == 0 {
			continue
		}
		for _, msg := range errs[f.name] {
			p.AddError(f.name, msg)
		}
		*f.value = nil
	}
	if valid.Username != nil && (target == nil || *valid.Username != target.Username) {
		taken, err := usernameTaken(ctx, ids, rb, actor, target, *valid.Username)
		if err != nil {
			return c, err
		}
		if taken {
			p.AddError("username", identity.MsgUsernameTaken)
			valid.Username = nil
		}
	}
	if err := checkFields(ctx, rb, actor, target, valid); err != nil {
		return c, err
	}
	return c, p.Err()
}

// usernameTaken 回傳 name 是否已被其他使用者使用。只對能設定這個帳號的 actor 查詢：修改別人或自己的
// 帳號要能管理 target（CanAdministerUser）；建立時呼叫端已確認 actor 能建立使用者。不能設定的 actor
// 一律回 false，由 checkFields 回 403，帳號存不存在的回應相同，不能藉此列舉帳號（包括看不到的使用者）。
// DRF 的 UniqueValidator 對所有人都檢查，這裡刻意不同（#67、ADR 0038）。
func usernameTaken(ctx context.Context, ids *identity.Service, rb *rbac.Service, actor identity.User, target *identity.User, name string) (bool, error) {
	var id int64
	if target != nil {
		admin, err := rb.CanAdministerUser(ctx, actor, *target)
		if err != nil || !admin {
			return false, err
		}
		id = target.ID
	}
	return ids.UsernameTaken(ctx, name, id)
}

// createUser 建立使用者：先以驗證當下的 actor 檢查（沒有權限時不必計算密碼雜湊），再由
// identityapi 在交易中鎖住 actor、以最新的內容重新檢查 CanAddUser 與 is_superuser 後寫入。
func (s *Server) createUser(ctx context.Context, p *resource.Payload) (user, error) {
	actor := currentUser(ctx)
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return user{}, err
	}
	if err := canAdd(ctx, rb, actor, userChanges{}); err != nil {
		return user{}, err
	}
	c, err := userInput(ctx, s.Users, rb, actor, nil, p)
	if err != nil {
		return user{}, err
	}
	created, err := s.ops.CreateUser(ctx, rb, c, func(ctx context.Context, rb *rbac.Service, actor identity.User) error {
		return canAdd(ctx, rb, actor, c)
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
	// CanChangeUser 與 checkFields 的 CanAdministerUser 以一次查詢算出（#48）。
	u := c.Apply(target)
	acc, err := rb.UserAccess(ctx, actor, target, u.Username != target.Username || u.Email != target.Email)
	if err != nil {
		return err
	}
	if !acc.Change {
		return resource.ErrPermissionDenied
	}
	return checkFieldsWith(actor, &target, c, func() (bool, error) { return acc.Administer, nil })
}

// checkFields 依 serializer 的欄位順序（username、email、is_superuser）檢查只有特定使用者能
// 設定的欄位，回傳第一個 403：
//   - username、email：DAB 的 UsernameAdminOnlyMixin、EmailAdminOnlyMixin，只有管理者能修改
//     （不含修改自己）；建立（target 為 nil）時不檢查。
//   - is_superuser：DAB 的 validate_is_superuser，只有 superuser 能設為 true。
func checkFields(ctx context.Context, rb *rbac.Service, actor identity.User, target *identity.User, c userChanges) error {
	return checkFieldsWith(actor, target, c, func() (bool, error) { return rb.CanAdministerUser(ctx, actor, *target) })
}

// checkFieldsWith 同 checkFields，administer 回傳 actor 能不能管理 target（CanAdministerUser），只在
// username 或 email 有修改時呼叫。
func checkFieldsWith(actor identity.User, target *identity.User, c userChanges, administer func() (bool, error)) error {
	if target != nil {
		u := c.Apply(*target)
		if u.Username != target.Username || u.Email != target.Email {
			admin, err := administer()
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
	if c.IsSuperuser != nil && *c.IsSuperuser && !actor.IsSuperuser {
		return resource.ErrPermissionDenied
	}
	return nil
}

// updateUser 修改使用者。權限先以讀取到的 cur 檢查（沒有權限時不必計算密碼雜湊），再由
// identityapi 在交易中鎖住使用者、以最新的內容重新檢查後寫入（ADR 0026、0027）。
func (s *Server) updateUser(ctx context.Context, cur user, p *resource.Payload) (user, error) {
	actor := currentUser(ctx)
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return user{}, err
	}
	if err := canChange(ctx, rb, actor, cur.User); err != nil {
		return user{}, err
	}
	c, err := userInput(ctx, s.Users, rb, actor, &cur.User, p)
	if err != nil {
		return user{}, err
	}
	err = s.ops.UpdateUser(ctx, rb, cur.ID, c, func(ctx context.Context, rb *rbac.Service, actor, target identity.User) error {
		return canApply(ctx, rb, actor, target, c)
	})
	if err != nil {
		return user{}, err
	}
	return reload(ctx, s.users(), cur.ID)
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
	return s.ops.DeleteUser(ctx, rb, u.ID, canChange)
}
