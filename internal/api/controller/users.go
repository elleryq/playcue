package controller

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/secret"
)

// user 是列表中的使用者、它的共同欄位與是否為 Platform Auditor。
type user struct {
	identity.User
	identityapi.Common
	auditor bool
}

type userSummaryFields struct {
	CreatedBy  *userSummary `json:"created_by,omitempty"`
	ModifiedBy *userSummary `json:"modified_by,omitempty"`
}

// userJSON 是 AWX UserSerializer 的欄位與順序。
type userJSON struct {
	ID              int64             `json:"id"`
	Type            string            `json:"type"`
	URL             string            `json:"url"`
	Related         links             `json:"related"`
	SummaryFields   userSummaryFields `json:"summary_fields"`
	Created         time.Time         `json:"created"`
	Modified        time.Time         `json:"modified"`
	Username        string            `json:"username"`
	FirstName       string            `json:"first_name"`
	LastName        string            `json:"last_name"`
	Email           string            `json:"email"`
	IsSuperuser     bool              `json:"is_superuser"`
	IsSystemAuditor bool              `json:"is_system_auditor"`
	Password        string            `json:"password"`
	LastLogin       *time.Time        `json:"last_login"`
}

const (
	maxUsername, maxName  = 150, 150
	maxEmail, maxPassword = 254, 128
	// encryptedPassword 是 AWX 輸出密碼的值；輸入這個值表示不修改。
	encryptedPassword = secret.Placeholder
	usernameHelp      = "Required. 150 characters or fewer. Letters, digits and @/./+/-/_ only."
	superuserHelp     = "Designates that this user has all permissions without explicitly assigning them."
	msgPasswordNew    = "Password required for new User."
	msgPasswordMax    = "Password max length is 128"
	msgDeleteUser     = "Cannot delete user."
)

func userFields() []render.Field {
	str := func(name, label string, maxLen int) render.Field {
		return field(name, render.FieldInfo{Type: "string", Label: label, MaxLength: new(maxLen), Filterable: new(true)})
	}
	return append(commonFields("user", "User", false),
		field("username", render.FieldInfo{
			Type: "string", Required: true, Label: "Username", HelpText: usernameHelp,
			MaxLength: new(maxUsername), Filterable: new(true),
		}),
		str("first_name", "First name", maxName),
		str("last_name", "Last name", maxName),
		field("email", render.FieldInfo{Type: "email", Label: "Email address", MaxLength: new(maxEmail), Filterable: new(true)}),
		field("is_superuser", render.FieldInfo{
			Type: "boolean", Label: "Superuser status", HelpText: superuserHelp, Filterable: new(true), HasDefault: true, Default: false,
		}),
		field("is_system_auditor", render.FieldInfo{
			Type: "boolean", Label: "Is system auditor", Filterable: new(false), HasDefault: true, Default: false,
		}),
		field("password", render.FieldInfo{
			Type: "string", Label: "Password", HelpText: "Field used to change the password.",
			Filterable: new(true), HasDefault: true, Default: "",
		}),
		field("last_login", render.FieldInfo{Type: "datetime", ReadOnly: true, Label: "Last login", Filterable: new(true)}),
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
		// AWX 的 UserPermission 在沒有資料時（OPTIONS）：superuser 或任一組織的管理者。
		CanCreate: func(ctx context.Context) (bool, error) {
			u := currentUser(ctx)
			if u.IsSuperuser {
				return true, nil
			}
			return s.RBAC.CanAddUser(ctx, u)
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
	rel := related(c, "users", resource.NamedURL([]string{u.Username}), u.CreatedByID, u.ModifiedByID)
	rel = append(rel, sub(c, "users", u.ID, "teams", "organizations", "admin_of_organizations", "credentials", "activity_stream", "tokens", "personal_tokens")...)
	return userJSON{
		ID: u.ID, Type: "user", URL: c.URL("users", u.ID),
		Related:       rel,
		SummaryFields: userSummaryFields{CreatedBy: u.CreatedBy, ModifiedBy: u.ModifiedBy},
		Created:       u.Created, Modified: u.Modified,
		Username: u.Username, FirstName: u.FirstName, LastName: u.LastName, Email: u.Email,
		IsSuperuser: u.IsSuperuser, IsSystemAuditor: u.auditor, Password: encryptedPassword, LastLogin: u.LastLogin,
	}
}

// userInput 依 AWX UserSerializer 的欄位驗證取出請求內容；target 為 nil 表示建立。
//
// 沒有出現的欄位保留原本的值。is_superuser、is_system_auditor 在 PUT 時也保留原本的值（AWX 會設為
// 預設值 false，ADR 0028）。password 的空字串與 $encrypted$ 表示不修改；建立時必填。帳號與 email
// 的格式以 identity 寫入時的規則檢查，與其他欄位錯誤一起回傳。
//
// 帳號格式正確時以 taken 查詢是否已被使用（AWX 的 UniqueValidator），錯誤與其他欄位錯誤一起回傳（#87）。
// taken 只對能設定這個帳號的 actor 查詢，否則回傳 false，不透露帳號是否存在（ADR 0038）。
func userInput(p *resource.Payload, target *identity.User, taken func(name string) (bool, error)) (identityapi.UserChanges, error) {
	var c identityapi.UserChanges
	str := func(name string, f resource.StringField) *string {
		f.NullAsEmpty = true
		if v, ok := p.String(name, f); ok {
			return &v
		}
		return nil
	}
	boolean := func(name string, f resource.BoolField) *bool {
		if v, ok := p.Bool(name, f); ok {
			return &v
		}
		return nil
	}
	c.Username = str("username", resource.StringField{Required: true, MaxLength: maxUsername})
	if c.Username != nil {
		// 驗證、唯一性與權限都以實際寫入的值比較（#31）。
		*c.Username = identity.NormalizeUsername(*c.Username)
	}
	c.FirstName = str("first_name", resource.StringField{AllowBlank: true, MaxLength: maxName})
	c.LastName = str("last_name", resource.StringField{AllowBlank: true, MaxLength: maxName})
	c.Email = str("email", resource.StringField{AllowBlank: true, MaxLength: maxEmail})
	// is_system_auditor 在 AWX 是一般的 BooleanField，不接受 null 與空字串；視為 false 會意外移除
	// Platform Auditor。
	c.IsSuperuser = boolean("is_superuser", resource.BoolField{NullAsFalse: true})
	c.IsAuditor = boolean("is_system_auditor", resource.BoolField{})
	c.Password = passwordInput(p, target == nil)

	var base identity.User
	if target != nil {
		base = *target
	}
	for name, msgs := range identity.ValidateUser(c.Apply(base)) {
		if !p.Has(name) || p.HasError(name) {
			// 沒有送出的欄位沿用原本的值，原本的值不合法時不是這個請求的錯。
			continue
		}
		for _, msg := range msgs {
			p.AddError(name, msg)
		}
	}
	if c.Username != nil && !p.HasError("username") && (target == nil || *c.Username != target.Username) {
		used, err := taken(*c.Username)
		if err != nil {
			return c, err
		}
		if used {
			p.AddError("username", identity.MsgUsernameTaken)
		}
	}
	return c, p.Err()
}

// passwordInput 取出 password（AWX 的 UserSerializer.validate_password）。回傳 nil 表示不修改。
func passwordInput(p *resource.Payload, creating bool) *string {
	v, ok := p.String("password", resource.StringField{AllowBlank: true, KeepWhitespace: true})
	if !ok {
		if creating && !p.HasError("password") {
			// 沒有送出時是預設值 ''，與送出空字串相同。
			p.AddError("password", msgPasswordNew)
		}
		return nil
	}
	switch {
	case creating && v == "":
		p.AddError("password", msgPasswordNew)
		return nil
	case utf8.RuneCountInString(v) > maxPassword:
		p.AddError("password", msgPasswordMax)
		return nil
	case v == encryptedPassword:
		if creating {
			// AWX 以 set_unusable_password 建立沒有密碼的使用者。
			return new("")
		}
		return nil
	case v == "":
		return nil
	}
	return &v
}

// createUser 處理 POST users/。與 AWX 的 UserPermission 相同，只有 superuser 能以這個端點建立
// 使用者；非 superuser 送出空的請求時，組織管理者繼續進行欄位驗證（回 400），其他人 403。
func (s *Server) createUser(ctx context.Context, p *resource.Payload) (user, error) {
	actor := currentUser(ctx)
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return user{}, err
	}
	if !actor.IsSuperuser {
		if !p.Empty() {
			return user{}, resource.ErrPermissionDenied
		}
		ok, err := rb.CanAddUser(ctx, actor)
		if err != nil {
			return user{}, err
		}
		if !ok {
			return user{}, resource.ErrPermissionDenied
		}
	}
	// 到這裡的 actor 是 superuser，或沒有送出內容（沒有帳號，不會查詢）。
	c, err := userInput(p, nil, func(name string) (bool, error) { return s.Users.UsernameTaken(ctx, name, 0) })
	if err != nil {
		return user{}, err
	}
	created, err := s.ops.CreateUser(ctx, rb, c, func(_ context.Context, _ *rbac.Service, actor identity.User) error {
		if !actor.IsSuperuser {
			return resource.ErrPermissionDenied
		}
		return nil
	})
	if err != nil {
		return user{}, err
	}
	return reload(ctx, s.users(), created.ID)
}

// updateUser 修改使用者，依 AWX 的順序檢查：
//
//  1. UserAccess.can_change（以請求的原始內容）：非 superuser 把 is_superuser 設為 true、為別人把
//     is_system_auditor 設為 true，或 CanChangeUser 為 false 時 403。
//  2. UserDetail.update_filter（只對非 superuser）：只有 superuser 能改的 is_superuser、
//     is_system_auditor，與只有管理者能改的 username、email（ADR 0028），以原始內容比對，有變更時
//     403 Cannot change ...。
//  3. 欄位驗證。
//
// 寫入由 identityapi 在交易中鎖住使用者後，以解析後的值與最新的內容重新檢查（checkUserChange）。
func (s *Server) updateUser(ctx context.Context, cur user, p *resource.Payload) (user, error) {
	actor := currentUser(ctx)
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return user{}, err
	}
	if !actor.IsSuperuser {
		if v, ok := rawValue(p, "is_superuser"); ok && pythonBool(v) {
			return user{}, resource.ErrPermissionDenied
		}
		if v, ok := rawValue(p, "is_system_auditor"); ok && pythonBool(v) && actor.ID != cur.ID {
			return user{}, resource.ErrPermissionDenied
		}
	}
	if err := canChange(ctx, rb, actor, cur.User); err != nil {
		return user{}, err
	}
	if err := updateFilter(ctx, rb, actor, cur, p); err != nil {
		return user{}, err
	}
	// updateFilter 已擋下不是管理者時修改帳號（Cannot change username），帳號有修改時 actor 能設定它。
	c, err := userInput(p, &cur.User, func(name string) (bool, error) { return s.Users.UsernameTaken(ctx, name, cur.ID) })
	if err != nil {
		return user{}, err
	}
	err = s.ops.UpdateUser(ctx, rb, cur.ID, c, func(ctx context.Context, rb *rbac.Service, actor, target identity.User) error {
		return checkUserChange(ctx, rb, actor, target, c)
	})
	if err != nil {
		return user{}, err
	}
	return reload(ctx, s.users(), cur.ID)
}

// updateFilter 是 AWX 的 UserDetail.update_filter：以請求的原始值與目前的值比對，型別不同也算修改
// （例如 is_superuser 送出字串 "false"），但數字 0、1 與布林值相等（同 Python）。null 與沒有出現的
// 欄位不比對。
func updateFilter(ctx context.Context, rb *rbac.Service, actor identity.User, cur user, p *resource.Payload) error {
	if actor.IsSuperuser {
		return nil
	}
	var bad []string
	differs := func(name string, current any) {
		if v, ok := rawValue(p, name); ok && v != nil && !pythonEqual(v, current) {
			bad = append(bad, name)
		}
	}
	differs("is_superuser", cur.IsSuperuser)
	differs("is_system_auditor", cur.auditor)
	admin, err := rb.CanAdministerUser(ctx, actor, cur.User)
	if err != nil {
		return err
	}
	if !admin {
		differs("username", cur.Username)
		differs("email", cur.Email)
	}
	if len(bad) > 0 {
		return cannotChange(bad)
	}
	return nil
}

// checkUserChange 在交易中以鎖住後的 actor 與 target 重新檢查：CanChangeUser，以及非 superuser 修改
// is_superuser、is_system_auditor，與不是管理者時修改 username、email。
func checkUserChange(ctx context.Context, rb *rbac.Service, actor, target identity.User, c identityapi.UserChanges) error {
	// CanChangeUser 與 CanAdministerUser 以一次查詢算出（#48）。
	u := c.Apply(target)
	acc, err := rb.UserAccess(ctx, actor, target, u.Username != target.Username || u.Email != target.Email)
	if err != nil {
		return err
	}
	if !acc.Change {
		return resource.ErrPermissionDenied
	}
	if actor.IsSuperuser {
		return nil
	}
	var bad []string
	if u.IsSuperuser != target.IsSuperuser {
		bad = append(bad, "is_superuser")
	}
	if c.IsAuditor != nil {
		auditors, err := rb.PlatformAuditors(ctx, []int64{target.ID})
		if err != nil {
			return err
		}
		if *c.IsAuditor != auditors[target.ID] {
			bad = append(bad, "is_system_auditor")
		}
	}
	if !acc.Administer && u.Username != target.Username {
		bad = append(bad, "username")
	}
	if !acc.Administer && u.Email != target.Email {
		bad = append(bad, "email")
	}
	if len(bad) > 0 {
		return cannotChange(bad)
	}
	return nil
}

// cannotChange 是 AWX update_filter 的 403。
func cannotChange(fields []string) error {
	return &resource.PermissionError{Detail: "Cannot change " + strings.Join(fields, ", ") + "."}
}

// canChange 檢查 actor 能不能修改 target；不能時 403。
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

// deleteUser 刪除使用者：不能刪除自己（AWX 的 UserAccess.can_delete；superuser 略過 DRF 的權限檢查，
// 由 UserDetail.destroy 以不同的訊息拒絕），需要 CanChangeUser；
// 由 identityapi 在交易中鎖住後重新檢查。
func (s *Server) deleteUser(ctx context.Context, u user) error {
	actor := currentUser(ctx)
	if actor.ID == u.ID {
		if actor.IsSuperuser {
			return &resource.PermissionError{Detail: msgDeleteUser}
		}
		return resource.ErrPermissionDenied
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
