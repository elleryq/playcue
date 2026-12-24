package identity_test

import (
	"bytes"
	"errors"
	"log/slog"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

// fast 是測試用的小參數。
var fast = password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}

// newDB 建立已套用 migration 的測試資料庫。
func newDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := migrated.NewPool(t)
	return pool
}

func newService(t *testing.T) (*identity.Service, *pgxpool.Pool) {
	t.Helper()
	pool := newDB(t)
	return identity.New(pool, password.New(fast, 0), nil), pool
}

// queryString 讀取一個 text 值（NULL 時為 "<nil>"），給測試檢查資料庫的內容。
func queryString(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var s *string
	if err := pool.QueryRow(t.Context(), sql, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return "<nil>"
	}
	return *s
}

// wantFieldError 確認 err 是 *core.ValidationError，且欄位 field 有訊息 msg。
func wantFieldError(t *testing.T, err error, field, msg string) {
	t.Helper()
	ve, ok := errors.AsType[*core.ValidationError](err)
	if !ok {
		t.Fatalf("err = %v, want *core.ValidationError", err)
	}
	if got := ve.Fields[field]; !reflect.DeepEqual(got, []string{msg}) {
		t.Errorf("%s errors = %q, want %q (all: %v)", field, got, msg, ve)
	}
}

func TestUserCRUD(t *testing.T) {
	ctx := t.Context()
	s, _ := newService(t)

	admin, err := s.CreateUser(ctx, nil, identity.User{Username: "admin", IsSuperuser: true}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if admin.ID == 0 || !admin.IsSuperuser || admin.CreatedByID != nil || admin.LastLogin != nil || admin.Created.IsZero() {
		t.Errorf("admin = %+v", admin)
	}

	alice, err := s.CreateUser(ctx, &admin.ID, identity.User{
		Username: "alice", Email: "alice@example.com", FirstName: "Alice", LastName: "Liddell",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if alice.CreatedByID == nil || *alice.CreatedByID != admin.ID || *alice.ModifiedByID != admin.ID {
		t.Errorf("alice created_by = %v, modified_by = %v", alice.CreatedByID, alice.ModifiedByID)
	}

	got, err := s.GetUser(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, alice) {
		t.Errorf("GetUser = %+v, want %+v", got, alice)
	}

	_, err = s.CreateUser(ctx, nil, identity.User{Username: "alice"}, "")
	wantFieldError(t, err, "username", "A user with that username already exists.")

	alice.Email = "a@example.org"
	alice.IsSuperuser = true
	updated, err := s.UpdateUser(ctx, nil, alice)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Email != "a@example.org" || !updated.IsSuperuser || updated.ModifiedByID != nil || !updated.Modified.After(alice.Modified) {
		t.Errorf("updated = %+v", updated)
	}
	if *updated.CreatedByID != admin.ID {
		t.Errorf("update changed created_by to %v", updated.CreatedByID)
	}

	updated.Username = "admin"
	_, err = s.UpdateUser(ctx, nil, updated)
	wantFieldError(t, err, "username", "A user with that username already exists.")

	if _, err := s.UpdateUser(ctx, nil, identity.User{ID: 999, Username: "x"}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("UpdateUser(missing) err = %v", err)
	}

	// 刪除建立者後，created_by 變成 NULL。
	if err := s.DeleteUser(ctx, nil, admin.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(ctx, nil, admin.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("DeleteUser twice err = %v", err)
	}
	if got, _ := s.GetUser(ctx, alice.ID); got.CreatedByID != nil {
		t.Errorf("created_by after deleting creator = %v", *got.CreatedByID)
	}
	if _, err := s.GetUser(ctx, admin.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("GetUser(deleted) err = %v", err)
	}
}

func TestListUsers(t *testing.T) {
	ctx := t.Context()
	s, _ := newService(t)
	for _, name := range []string{"carol", "alice", "bob"} {
		if _, err := s.CreateUser(ctx, nil, identity.User{Username: name, Email: name + "@example.com"}, "pw"); err != nil {
			t.Fatal(err)
		}
	}

	parse := func(raw string) *query.Query {
		t.Helper()
		v, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatal(err)
		}
		q, err := query.Parse(identity.UserSchema, v)
		if err != nil {
			t.Fatalf("Parse(%q): %v", raw, err)
		}
		return q
	}
	names := func(q *query.Query) []string {
		t.Helper()
		users, err := s.ListUsers(ctx, q, -1, 0)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, u := range users {
			out = append(out, u.Username)
		}
		return out
	}

	if got := names(parse("")); !reflect.DeepEqual(got, []string{"alice", "bob", "carol"}) {
		t.Errorf("default order = %v", got)
	}
	if got := names(parse("search=BOB")); !reflect.DeepEqual(got, []string{"bob"}) {
		t.Errorf("search = %v", got)
	}
	if got := names(parse("email__startswith=c&order_by=-id")); !reflect.DeepEqual(got, []string{"carol"}) {
		t.Errorf("filter = %v", got)
	}
	n, err := s.CountUsers(ctx, parse("username__in=alice,bob"))
	if err != nil || n != 2 {
		t.Errorf("CountUsers = %d, %v", n, err)
	}

	// password 不可篩選。
	_, err = query.Parse(identity.UserSchema, url.Values{"password__startswith": {"$argon2id"}})
	if qe, ok := query.AsError(err); !ok || !qe.Forbidden {
		t.Errorf("filter on password err = %v", err)
	}

	// 其他資源的查詢不能拿來查使用者。
	if _, err := s.ListUsers(ctx, query.New(identity.TeamSchema), -1, 0); err == nil {
		t.Error("ListUsers accepted a team query")
	}
}

func TestUserValidation(t *testing.T) {
	ctx := t.Context()
	s, pool := newService(t)
	tests := []struct {
		user       identity.User
		field, msg string
	}{
		{identity.User{}, "username", "This field may not be blank."},
		{identity.User{Username: "has space"}, "username", "Enter a valid username. This value may contain only letters, numbers, and @/./+/-/_ characters."},
		{identity.User{Username: "semi;colon"}, "username", "Enter a valid username. This value may contain only letters, numbers, and @/./+/-/_ characters."},
		{identity.User{Username: "trailing\n"}, "username", "Enter a valid username. This value may contain only letters, numbers, and @/./+/-/_ characters."},
		{identity.User{Username: strings.Repeat("a", 151)}, "username", "Ensure this field has no more than 150 characters."},
		{identity.User{Username: "nul\x00"}, "username", "Null characters are not allowed."},
		{identity.User{Username: "u", Email: "not-an-email"}, "email", "Enter a valid email address."},
		{identity.User{Username: "u", Email: "Alice <a@example.com>"}, "email", "Enter a valid email address."},
		{identity.User{Username: "u", Email: "a@foo"}, "email", "Enter a valid email address."},
		{identity.User{Username: "u", FirstName: strings.Repeat("名", 151)}, "first_name", "Ensure this field has no more than 150 characters."},
		{identity.User{Username: "u", LastName: strings.Repeat("x", 151)}, "last_name", "Ensure this field has no more than 150 characters."},
	}
	for _, tt := range tests {
		_, err := s.CreateUser(ctx, nil, tt.user, "pw")
		wantFieldError(t, err, tt.field, tt.msg)
	}

	// 修改時只驗證有改變的欄位：資料庫中已存的值不合法時，修改其他欄位與密碼仍然成功（#68）。
	u, err := s.CreateUser(ctx, nil, identity.User{Username: "legacy"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE users SET email = 'legacy@nodomain x', username = 'legacy user' WHERE id = $1", u.ID); err != nil {
		t.Fatal(err)
	}
	cur, err := s.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	cur.FirstName = "Legacy"
	if _, err := s.UpdateUser(ctx, nil, cur); err != nil {
		t.Errorf("UpdateUser with a stored invalid value: %v", err)
	}
	h, err := s.HashPassword(ctx, "new")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateUserWithHash(ctx, nil, cur, h); err != nil {
		t.Errorf("UpdateUserWithHash with a stored invalid value: %v", err)
	}
	// 修改的欄位仍然驗證，沒有修改的不合法欄位不一起回報。
	bad := cur
	bad.Email = "still-not-an-email"
	_, err = s.UpdateUser(ctx, nil, bad)
	wantFieldError(t, err, "email", "Enter a valid email address.")
	if ve, ok := errors.AsType[*core.ValidationError](err); ok && len(ve.Fields["username"]) > 0 {
		t.Errorf("unchanged username reported: %v", ve.Fields)
	}
	_, err = s.UpdateUserWithHash(ctx, nil, bad, h)
	wantFieldError(t, err, "email", "Enter a valid email address.")

	// 帳號以 NFKC 正規化後寫入，全形與半形是同一個帳號（#31）。
	full, err := s.CreateUser(ctx, nil, identity.User{Username: "ｆｕｌｌ"}, "pw")
	if err != nil || full.Username != "full" {
		t.Fatalf("CreateUser(ｆｕｌｌ) = %q, %v; want full", full.Username, err)
	}
	_, err = s.CreateUser(ctx, nil, identity.User{Username: "full"}, "pw")
	wantFieldError(t, err, "username", "A user with that username already exists.")
	full.Username = "ｆｕｌｌ２"
	if full, err = s.UpdateUser(ctx, nil, full); err != nil || full.Username != "full2" {
		t.Errorf("UpdateUser(ｆｕｌｌ２) = %q, %v; want full2", full.Username, err)
	}
	// 資料庫中沒有正規化的帳號（舊版寫入）：修改其他欄位時保持原樣，不因正規化後相撞而失敗。
	if _, err := pool.Exec(ctx, "UPDATE users SET username = 'ｌｅｇａｃｙ２' WHERE id = $1", u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, nil, identity.User{Username: "legacy2"}, "pw"); err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored.FirstName = "Kept"
	if got, err := s.UpdateUser(ctx, nil, stored); err != nil || got.Username != "ｌｅｇａｃｙ２" {
		t.Errorf("UpdateUser(first_name) of an unnormalized username = %q, %v; want unchanged", got.Username, err)
	}
	// 正規化之後才超過長度上限（ﬃ 展開成 3 個字元）。
	stored.Username = strings.Repeat("ﬃ", 60)
	_, err = s.UpdateUser(ctx, nil, stored)
	wantFieldError(t, err, "username", "Ensure this field has no more than 150 characters.")

	// Unicode 字母與數字、@.+-_ 都可以使用；150 個字元（非位元組）不超過上限。
	for _, name := range []string{"王小明", "user.name@example.com", "a+b-c_d", "١٢٣", strings.Repeat("名", 150)} {
		if _, err := s.CreateUser(ctx, nil, identity.User{Username: name, Email: "x@localhost"}, ""); err != nil {
			t.Errorf("CreateUser(%q): %v", name, err)
		}
	}
}

func TestAuthenticate(t *testing.T) {
	ctx := t.Context()
	s, pool := newService(t)
	alice, err := s.CreateUser(ctx, nil, identity.User{Username: "alice"}, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, nil, identity.User{Username: "external"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := queryString(t, pool, "SELECT password FROM users WHERE username = 'external'"); got != "<nil>" {
		t.Errorf("password without local password = %q, want NULL", got)
	}

	u, err := s.Authenticate(ctx, "alice", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != alice.ID {
		t.Errorf("Authenticate returned user %d, want %d", u.ID, alice.ID)
	}
	for _, tt := range []struct{ username, pw string }{
		{"alice", "wrong"},
		{"alice", ""},
		{"ALICE", "correct horse"},
		{"nobody", "correct horse"},
		{"external", ""},
		{"external", "anything"},
		// PostgreSQL 的 text 不接受的帳號也是帳密錯誤，不是資料庫錯誤。
		{"ali\x00ce", "correct horse"},
		{"\xff", "correct horse"},
	} {
		if _, err := s.Authenticate(ctx, tt.username, tt.pw); !errors.Is(err, identity.ErrInvalidCredentials) {
			t.Errorf("Authenticate(%q, %q) err = %v, want ErrInvalidCredentials", tt.username, tt.pw, err)
		}
	}

	// Authenticate 不更新 last_login；RecordLogin 才會。
	if u.LastLogin != nil {
		t.Errorf("last_login = %v after Authenticate", u.LastLogin)
	}
	if err := s.RecordLogin(ctx, alice.ID); err != nil {
		t.Fatal(err)
	}
	if u, _ := s.GetUser(ctx, alice.ID); u.LastLogin == nil {
		t.Error("last_login is nil after RecordLogin")
	}
	if err := s.RecordLogin(ctx, 999); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("RecordLogin(missing) err = %v", err)
	}

	// 移除本地密碼後不能登入；重新設定後可以。
	if err := s.SetPassword(ctx, nil, alice.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, "alice", "correct horse"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Errorf("Authenticate after removing password err = %v", err)
	}
	if err := s.SetPassword(ctx, nil, alice.ID, "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, "alice", "new"); err != nil {
		t.Errorf("Authenticate with new password: %v", err)
	}

	// PasswordHash 的零值不是「沒有本地密碼」：回傳錯誤，不清除密碼。
	if err := s.SetPasswordHash(ctx, nil, alice.ID, identity.PasswordHash{}); !errors.Is(err, identity.ErrNoPasswordHash) {
		t.Errorf("SetPasswordHash(zero) err = %v", err)
	}
	if _, err := s.Authenticate(ctx, "alice", "new"); err != nil {
		t.Errorf("password cleared by zero PasswordHash: %v", err)
	}
	if err := s.SetPassword(ctx, nil, 999, "x"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("SetPassword(missing) err = %v", err)
	}

	// 資料庫中的雜湊損壞時登入失敗，不回傳其他錯誤。
	if _, err := s.CreateUser(ctx, nil, identity.User{Username: "broken"}, "pw"); err != nil {
		t.Fatal(err)
	}
	queryString(t, pool, "UPDATE users SET password = 'garbage' WHERE username = 'broken' RETURNING username")
	if _, err := s.Authenticate(ctx, "broken", "pw"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Errorf("Authenticate with malformed hash err = %v", err)
	}
}

func TestAuthenticateRehash(t *testing.T) {
	ctx := t.Context()
	old, pool := newService(t)
	u, err := old.CreateUser(ctx, nil, identity.User{Username: "alice"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	before := queryString(t, pool, "SELECT password FROM users WHERE id = $1", u.ID)
	if !strings.Contains(before, "$m=64,t=1,p=1$") {
		t.Fatalf("password = %q", before)
	}

	// 換成新參數的 Service（同一個資料庫）。
	stronger := fast
	stronger.Time = 2
	s := identity.New(pool, password.New(stronger, 0), nil)

	if _, err := s.Authenticate(ctx, "alice", "wrong"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if got := queryString(t, pool, "SELECT password FROM users WHERE id = $1", u.ID); got != before {
		t.Error("failed login rehashed the password")
	}

	if _, err := s.Authenticate(ctx, "alice", "pw"); err != nil {
		t.Fatal(err)
	}
	after := queryString(t, pool, "SELECT password FROM users WHERE id = $1", u.ID)
	if !strings.Contains(after, "$m=64,t=2,p=1$") {
		t.Errorf("password after login = %q, want rehashed with t=2", after)
	}
	if _, err := s.Authenticate(ctx, "alice", "pw"); err != nil {
		t.Errorf("Authenticate after rehash: %v", err)
	}

	// 升級期間舊版本（參數較弱）也在執行：不把雜湊改回舊參數，兩邊交替登入也不會來回改寫。
	for range 3 {
		for _, svc := range []*identity.Service{old, s} {
			if _, err := svc.Authenticate(ctx, "alice", "pw"); err != nil {
				t.Fatal(err)
			}
			if got := queryString(t, pool, "SELECT password FROM users WHERE id = $1", u.ID); got != after {
				t.Fatalf("password changed to %q, want it to stay %q", got, after)
			}
		}
	}
	// 重新雜湊不算修改使用者。
	if got, _ := s.GetUser(ctx, u.ID); !got.Modified.Equal(u.Modified) {
		t.Errorf("modified changed from %v to %v", u.Modified, got.Modified)
	}
}

func TestOrganizationsAndTeams(t *testing.T) {
	ctx := t.Context()
	s, _ := newService(t)

	org, err := s.CreateOrganization(ctx, nil, identity.Organization{Name: "Default", Description: "d"})
	if err != nil {
		t.Fatal(err)
	}
	acme, err := s.CreateOrganization(ctx, nil, identity.Organization{Name: "Acme", MaxHosts: 10})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateOrganization(ctx, nil, identity.Organization{Name: "Default"})
	wantFieldError(t, err, "name", "Organization with this Name already exists.")
	_, err = s.CreateOrganization(ctx, nil, identity.Organization{Name: "x", MaxHosts: -1})
	wantFieldError(t, err, "max_hosts", "Ensure this value is greater than or equal to 0.")
	_, err = s.CreateOrganization(ctx, nil, identity.Organization{Name: strings.Repeat("o", 513)})
	wantFieldError(t, err, "name", "Ensure this field has no more than 512 characters.")
	_, err = s.CreateOrganization(ctx, nil, identity.Organization{})
	wantFieldError(t, err, "name", "This field may not be blank.")

	acme.Description = "ACME Corp."
	acme, err = s.UpdateOrganization(ctx, nil, acme)
	if err != nil || acme.Description != "ACME Corp." || acme.MaxHosts != 10 {
		t.Fatalf("UpdateOrganization = %+v, %v", acme, err)
	}

	// 同一個組織內 name 唯一；不同組織可以同名。
	ops, err := s.CreateTeam(ctx, nil, identity.Team{Name: "ops", OrganizationID: org.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTeam(ctx, nil, identity.Team{Name: "ops", OrganizationID: acme.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTeam(ctx, nil, identity.Team{Name: "dev", OrganizationID: org.ID}); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateTeam(ctx, nil, identity.Team{Name: "ops", OrganizationID: org.ID})
	if ve, ok := errors.AsType[*core.ValidationError](err); !ok ||
		!reflect.DeepEqual(ve.NonField, []string{"Team with this Organization and Name already exists."}) {
		t.Errorf("duplicate team err = %v", err)
	}
	_, err = s.CreateTeam(ctx, nil, identity.Team{Name: "x", OrganizationID: 999})
	wantFieldError(t, err, "organization", `Invalid pk "999" - object does not exist.`)
	_, err = s.CreateTeam(ctx, nil, identity.Team{Name: "x"})
	wantFieldError(t, err, "organization", "This field may not be null.")

	// 團隊可以移到另一個組織，但不能與該組織的團隊同名。
	ops.OrganizationID = acme.ID
	_, err = s.UpdateTeam(ctx, nil, ops)
	if _, ok := errors.AsType[*core.ValidationError](err); !ok {
		t.Errorf("moving team to org with same name err = %v", err)
	}
	ops.Name = "ops2"
	if ops, err = s.UpdateTeam(ctx, nil, ops); err != nil || ops.OrganizationID != acme.ID {
		t.Fatalf("UpdateTeam = %+v, %v", ops, err)
	}

	// 預設排序：organization__name、name。
	teams, err := s.ListTeams(ctx, query.New(identity.TeamSchema), -1, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tm := range teams {
		got = append(got, tm.Name)
	}
	if want := []string{"ops", "ops2", "dev"}; !reflect.DeepEqual(got, want) {
		t.Errorf("teams = %v, want %v", got, want)
	}

	// 經過關聯只能用組織的摘要欄位；組織不能以團隊篩選（ADR 0037）。
	q, err := query.Parse(identity.TeamSchema, url.Values{"organization__name": {org.Name}})
	if err != nil {
		t.Fatal(err)
	}
	if teams, err := s.ListTeams(ctx, q, -1, 0); err != nil || len(teams) != 1 || teams[0].Name != "dev" {
		t.Errorf("teams of %s = %+v, %v", org.Name, teams, err)
	}
	for _, c := range []struct {
		schema *query.Schema
		key    string
	}{
		{identity.OrganizationSchema, "teams__name"},
		{identity.TeamSchema, "organization__max_hosts"},
		{identity.TeamSchema, "organization__created_by__username"},
	} {
		if _, err := query.Parse(c.schema, url.Values{c.key: {"1"}}); err == nil {
			t.Errorf("%s: no error", c.key)
		}
	}

	// 刪除組織時一併刪除團隊。
	if err := s.DeleteOrganization(ctx, nil, acme.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetTeam(ctx, ops.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("team of deleted organization err = %v", err)
	}
	n, err := s.CountTeams(ctx, query.New(identity.TeamSchema))
	if err != nil || n != 1 {
		t.Errorf("CountTeams = %d, %v", n, err)
	}
	if err := s.DeleteTeam(ctx, nil, ops.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("DeleteTeam(deleted) err = %v", err)
	}
	if err := s.DeleteOrganization(ctx, nil, acme.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("DeleteOrganization(deleted) err = %v", err)
	}
}

// 違反 constraint 時每次回傳新的錯誤，呼叫端修改它不會影響之後的錯誤。
func TestConstraintErrorIsNotShared(t *testing.T) {
	ctx := t.Context()
	s, _ := newService(t)
	if _, err := s.CreateUser(ctx, nil, identity.User{Username: "alice"}, ""); err != nil {
		t.Fatal(err)
	}
	_, err := s.CreateUser(ctx, nil, identity.User{Username: "alice"}, "")
	ve, ok := errors.AsType[*core.ValidationError](err)
	if !ok {
		t.Fatalf("err = %v", err)
	}
	ve.AddField("username", "extra")
	_, err = s.CreateUser(ctx, nil, identity.User{Username: "alice"}, "")
	wantFieldError(t, err, "username", "A user with that username already exists.")
}

// actor 不是存在的使用者（例如操作期間被刪除）時回傳 ErrUnknownActor，不是資料庫錯誤。
func TestUnknownActor(t *testing.T) {
	ctx := t.Context()
	s, _ := newService(t)
	alice, err := s.CreateUser(ctx, nil, identity.User{Username: "alice"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	org, err := s.CreateOrganization(ctx, nil, identity.Organization{Name: "Default"})
	if err != nil {
		t.Fatal(err)
	}
	team, err := s.CreateTeam(ctx, nil, identity.Team{Name: "ops", OrganizationID: org.ID})
	if err != nil {
		t.Fatal(err)
	}

	ghost := new(int64(999))
	calls := map[string]func() error{
		"CreateUser": func() error {
			_, err := s.CreateUser(ctx, ghost, identity.User{Username: "bob"}, "pw")
			return err
		},
		"UpdateUser":  func() error { _, err := s.UpdateUser(ctx, ghost, alice); return err },
		"SetPassword": func() error { return s.SetPassword(ctx, ghost, alice.ID, "new") },
		"CreateOrganization": func() error {
			_, err := s.CreateOrganization(ctx, ghost, identity.Organization{Name: "Acme"})
			return err
		},
		"UpdateOrganization": func() error { _, err := s.UpdateOrganization(ctx, ghost, org); return err },
		"CreateTeam": func() error {
			_, err := s.CreateTeam(ctx, ghost, identity.Team{Name: "dev", OrganizationID: org.ID})
			return err
		},
		"UpdateTeam": func() error { _, err := s.UpdateTeam(ctx, ghost, team); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, identity.ErrUnknownActor) {
			t.Errorf("%s err = %v, want ErrUnknownActor", name, err)
		}
	}
}

// 格式錯誤的雜湊只記一次 log；換成另一個格式錯誤的值時再記一次。
func TestMalformedHashLoggedOnce(t *testing.T) {
	ctx := t.Context()
	pool := newDB(t)
	var buf bytes.Buffer
	s := identity.New(pool, password.New(fast, 0), slog.New(slog.NewTextHandler(&buf, nil)))
	if _, err := s.CreateUser(ctx, nil, identity.User{Username: "broken"}, "pw"); err != nil {
		t.Fatal(err)
	}
	logs := func() int { return strings.Count(buf.String(), "stored password hash is malformed") }

	queryString(t, pool, "UPDATE users SET password = 'garbage' WHERE username = 'broken' RETURNING username")
	for range 3 {
		if _, err := s.Authenticate(ctx, "broken", "pw"); !errors.Is(err, identity.ErrInvalidCredentials) {
			t.Fatalf("err = %v", err)
		}
	}
	if n := logs(); n != 1 {
		t.Errorf("logged %d times, want 1", n)
	}

	queryString(t, pool, "UPDATE users SET password = 'other garbage' WHERE username = 'broken' RETURNING username")
	for range 2 {
		_, _ = s.Authenticate(ctx, "broken", "pw")
	}
	if n := logs(); n != 2 {
		t.Errorf("logged %d times after the hash changed, want 2", n)
	}
	if strings.Contains(buf.String(), "garbage") {
		t.Error("log contains the stored hash")
	}
}

// 同時建立同名的使用者與團隊時，只有一個成功，其他都是驗證錯誤。
func TestConcurrentCreate(t *testing.T) {
	ctx := t.Context()
	s, _ := newService(t)
	org, err := s.CreateOrganization(ctx, nil, identity.Organization{Name: "Default"})
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	run := func(name string, create func() error) {
		t.Helper()
		var (
			mu   sync.Mutex
			errs []error
		)
		together(n, func() {
			err := create()
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		})
		ok := 0
		for _, err := range errs {
			if err == nil {
				ok++
			} else if _, isVE := errors.AsType[*core.ValidationError](err); !isVE {
				t.Errorf("%s: err = %v, want *core.ValidationError", name, err)
			}
		}
		if ok != 1 {
			t.Errorf("%s: %d succeeded, want 1", name, ok)
		}
	}
	run("user", func() error {
		_, err := s.CreateUser(ctx, nil, identity.User{Username: "alice"}, "pw")
		return err
	})
	run("team", func() error {
		_, err := s.CreateTeam(ctx, nil, identity.Team{Name: "ops", OrganizationID: org.ID})
		return err
	})
}

// 並行登入同時觸發重新雜湊時，所有登入都成功，最後的雜湊是新參數且可以驗證。
func TestConcurrentAuthenticateRehash(t *testing.T) {
	ctx := t.Context()
	old, pool := newService(t)
	u, err := old.CreateUser(ctx, nil, identity.User{Username: "alice"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	stronger := fast
	stronger.Time = 2
	var buf syncBuffer
	s := identity.New(pool, password.New(stronger, 0), slog.New(slog.NewTextHandler(&buf, nil)))

	together(8, func() {
		if _, err := s.Authenticate(ctx, "alice", "pw"); err != nil {
			t.Errorf("Authenticate: %v", err)
		}
	})

	after := queryString(t, pool, "SELECT password FROM users WHERE id = $1", u.ID)
	if !strings.Contains(after, "$m=64,t=2,p=1$") {
		t.Errorf("password = %q, want rehashed with t=2", after)
	}
	if _, err := s.Authenticate(ctx, "alice", "pw"); err != nil {
		t.Errorf("Authenticate after concurrent rehash: %v", err)
	}
	// 以舊雜湊為條件寫回，只有一個請求真的寫入。
	if n := strings.Count(buf.String(), "rehashed password"); n != 1 {
		t.Errorf("rehashed %d times, want 1", n)
	}
}

// together 以 n 個 goroutine 執行 fn，等所有 goroutine 都啟動後才一起放行，全部結束後回傳。
// 只用 wg.Go 啟動的話，goroutine 啟動得慢時請求等於依序執行，測不到競爭的情況（#30）。
func together(n int, fn func()) {
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	ready.Add(n)
	for range n {
		done.Go(func() {
			ready.Done()
			<-start
			fn()
		})
	}
	ready.Wait()
	close(start)
	done.Wait()
}

// syncBuffer 是可以同時寫入的 bytes.Buffer，給並行測試的 log 使用。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// UsernameTaken 依 id 排除自己，大小寫不同視為不同的帳號（同 Django 的 unique），PostgreSQL 的 text
// 不接受的字串回 false（#67）。
func TestUsernameTaken(t *testing.T) {
	ctx := t.Context()
	s, _ := newService(t)
	alice, err := s.CreateUser(ctx, nil, identity.User{Username: "alice"}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		id   int64
		want bool
	}{
		{"alice", 0, true},
		{"alice", alice.ID, false},
		{"alice", alice.ID + 1, true},
		{"Alice", 0, false},
		{"bob", 0, false},
		{"al\x00ice", 0, false},
		{"\xff", 0, false},
	} {
		got, err := s.UsernameTaken(ctx, c.name, c.id)
		if err != nil || got != c.want {
			t.Errorf("UsernameTaken(%q, %d) = %v, %v; want %v", c.name, c.id, got, err, c.want)
		}
	}
}
