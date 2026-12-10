package gateway

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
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

// userInput 從請求內容取出使用者的欄位，沒有出現的欄位保留 u 原本的值。回傳新的密碼（沒有時為 nil）。
// 非 superuser 把 is_superuser 設為 true 時回傳 ErrPermissionDenied（DAB 的 validate_is_superuser）。
func userInput(ctx context.Context, p *resource.Payload, u *identity.User) (*string, error) {
	if v, ok := p.String("username", resource.StringField{Required: true, MaxLength: maxUsername}); ok {
		u.Username = v
	}
	if v, ok := p.String("email", resource.StringField{AllowBlank: true, MaxLength: maxEmail}); ok {
		u.Email = v
	}
	if v, ok := p.String("first_name", resource.StringField{AllowBlank: true, MaxLength: maxName}); ok {
		u.FirstName = v
	}
	if v, ok := p.String("last_name", resource.StringField{AllowBlank: true, MaxLength: maxName}); ok {
		u.LastName = v
	}
	var pw *string
	if v, ok := p.String("password", resource.StringField{MaxLength: maxPassword, KeepWhitespace: true}); ok {
		pw = &v
	}
	if v, ok := p.Bool("is_superuser", resource.BoolField{}); ok {
		if v && !currentUser(ctx).IsSuperuser {
			return nil, resource.ErrPermissionDenied
		}
		u.IsSuperuser = v
	}
	return pw, p.Err()
}

func (s *Server) createUser(ctx context.Context, p *resource.Payload) (user, error) {
	ok, err := s.RBAC.CanAddUser(ctx, currentUser(ctx))
	if err != nil {
		return user{}, err
	}
	if !ok {
		return user{}, resource.ErrPermissionDenied
	}
	var u identity.User
	pw, err := userInput(ctx, p, &u)
	if err != nil {
		return user{}, err
	}
	created, err := s.Users.CreateUser(ctx, actorID(ctx), u, deref(pw))
	if err != nil {
		return user{}, err
	}
	return reload(ctx, s.users(), created.ID)
}

func (s *Server) updateUser(ctx context.Context, cur user, p *resource.Payload) (user, error) {
	actor := currentUser(ctx)
	ok, err := s.RBAC.CanChangeUser(ctx, actor, cur.User)
	if err != nil {
		return user{}, err
	}
	if !ok {
		return user{}, resource.ErrPermissionDenied
	}
	u := cur.User
	pw, err := userInput(ctx, p, &u)
	if err != nil {
		return user{}, err
	}
	// DAB 的 UsernameAdminOnlyMixin、EmailAdminOnlyMixin：只有管理者能修改（不含修改自己）。
	if u.Username != cur.Username || u.Email != cur.Email {
		admin, err := s.RBAC.CanAdministerUser(ctx, actor, cur.User)
		if err != nil {
			return user{}, err
		}
		switch {
		case admin:
		case u.Username != cur.Username:
			return user{}, &resource.PermissionError{Detail: msgUsernameAdminOnly}
		default:
			return user{}, &resource.PermissionError{Detail: msgEmailAdminOnly}
		}
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := s.Users.WithTx(tx)
		if _, err := ids.UpdateUser(ctx, actorID(ctx), u); err != nil {
			return err
		}
		if pw != nil {
			return ids.SetPassword(ctx, actorID(ctx), u.ID, *pw)
		}
		return nil
	})
	if err != nil {
		return user{}, err
	}
	if pw != nil {
		s.logoutOtherSessions(ctx, u.ID)
	}
	return reload(ctx, s.users(), cur.ID)
}

// logoutOtherSessions 在修改密碼後刪除使用者的 session；修改自己的密碼時保留目前的 session
// （ADR 0026）。失敗只記錄：密碼已經修改，不因此回錯誤。
func (s *Server) logoutOtherSessions(ctx context.Context, userID int64) {
	var keep *auth.Session
	if id := auth.FromContext(ctx).Identity; id != nil && id.User.ID == userID {
		keep = id.Session
	}
	if _, err := s.Sessions.DeleteOtherUser(ctx, userID, keep); err != nil {
		s.Logger.ErrorContext(ctx, "delete sessions after password change", "user_id", userID, "error", err)
	}
}

func (s *Server) deleteUser(ctx context.Context, u user) error {
	actor := currentUser(ctx)
	if actor.ID == u.ID {
		return &resource.PermissionError{Detail: msgCannotDeleteSelf}
	}
	ok, err := s.RBAC.CanChangeUser(ctx, actor, u.User)
	if err != nil {
		return err
	}
	if !ok {
		return resource.ErrPermissionDenied
	}
	return s.Users.DeleteUser(ctx, u.ID)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
