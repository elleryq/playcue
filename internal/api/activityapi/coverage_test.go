package activityapi_test

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

type obj = map[string]any

// write 是一個寫入請求與預期的紀錄（"<操作> <物件類型>"，依寫入的順序）。prepare 建立請求需要的物件，
// 回傳路徑中的 key（路徑沒有 {key} 時忽略）與請求內容。
type write struct {
	prepare func(f *fixture) (key string, body any)
	want    []string
}

// fixture 提供每個案例自己的物件。
type fixture struct {
	*apitest.Env
	n int
}

func (f *fixture) name() string { f.n++; return fmt.Sprintf("x%d", f.n) }

func (f *fixture) user() identity.User        { f.T.Helper(); return f.User(f.name(), false) }
func (f *fixture) org() identity.Organization { f.T.Helper(); return f.Org(f.name()) }
func (f *fixture) team() identity.Team        { f.T.Helper(); return f.Team(f.name(), f.OrgA) }
func (f *fixture) role(name string) int64     { f.T.Helper(); return f.roleDefinition(name).ID }

func (f *fixture) memberID(org int64) int64 {
	f.T.Helper()
	u := f.user()
	f.Assign(rbac.OrganizationMember, u, &org)
	return u.ID
}

func (f *fixture) roleDefinition(name string) rbac.RoleDefinition {
	f.T.Helper()
	rd, err := f.RBAC.GetRoleDefinitionByName(f.T.Context(), name)
	if err != nil {
		f.T.Fatal(err)
	}
	return rd
}

func (f *fixture) customRole() rbac.RoleDefinition {
	f.T.Helper()
	org := rbac.TypeOrganization
	rd, err := f.RBAC.CreateRoleDefinition(f.T.Context(), nil, rbac.RoleDefinition{
		Name: f.name(), ContentType: &org, Permissions: []string{rbac.ViewOrganization},
	})
	if err != nil {
		f.T.Fatal(err)
	}
	return rd
}

func (f *fixture) token() string {
	f.T.Helper()
	id, _, err := auth.NewTokens(f.Pool, f.Settings).Create(f.T.Context(), &auth.Identity{User: f.Super}, auth.ScopeWrite, "")
	if err != nil {
		f.T.Fatal(err)
	}
	return apitest.ID(id)
}

func (f *fixture) lastID(table string) string {
	f.T.Helper()
	var id int64
	if err := f.Pool.QueryRow(f.T.Context(), "SELECT max(id) FROM "+table).Scan(&id); err != nil {
		f.T.Fatal(err)
	}
	return apitest.ID(id)
}

func noKey(body func(f *fixture) any) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) { return "", body(f) }
}

func renamed(id func(f *fixture) int64) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) { return apitest.ID(id(f)), obj{"name": f.name(), "description": "d"} }
}

func deleted(id func(f *fixture) int64) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) { return apitest.ID(id(f)), nil }
}

var (
	userID = func(f *fixture) int64 { return f.user().ID }
	orgID  = func(f *fixture) int64 { return f.org().ID }
	teamID = func(f *fixture) int64 { return f.team().ID }
	roleID = func(f *fixture) int64 { return f.customRole().ID }
)

// writes 是所有會寫入資料的端點（"<方法> <不含前綴的路徑>"）。兩套 API 的路徑相同時行為也相同，共用
// 一個案例；變體以 "#" 區分。
var writes = map[string]write{
	"POST users/": {noKey(func(f *fixture) any { return obj{"username": f.name(), "password": "pw"} }), []string{"create user"}},
	"PUT users/{key}/": {func(f *fixture) (string, any) {
		return apitest.ID(f.user().ID), obj{"username": f.name(), "email": "x@example.com"}
	}, []string{"update user"}},
	"PATCH users/{key}/": {func(f *fixture) (string, any) { return apitest.ID(f.user().ID), obj{"first_name": "X"} }, []string{"update user"}},
	"PATCH users/{key}/#password": {func(f *fixture) (string, any) {
		return apitest.ID(f.user().ID), obj{"last_name": "Y", "password": "new"}
	}, []string{"update user"}},
	"DELETE users/{key}/": {deleted(userID), []string{"delete user"}},

	"POST organizations/":         {noKey(func(f *fixture) any { return obj{"name": f.name()} }), []string{"create organization"}},
	"PUT organizations/{key}/":    {renamed(orgID), []string{"update organization"}},
	"PATCH organizations/{key}/":  {renamed(orgID), []string{"update organization"}},
	"DELETE organizations/{key}/": {deleted(orgID), []string{"delete organization"}},
	"DELETE organizations/{key}/#teams": {func(f *fixture) (string, any) {
		o := f.org()
		f.Team("a", o)
		f.Team("b", o)
		return apitest.ID(o.ID), nil
	}, []string{"delete team", "delete team", "delete organization"}},

	"POST teams/": {noKey(func(f *fixture) any { return obj{"name": f.name(), "organization": f.OrgA.ID} }), []string{"create team"}},
	"PUT teams/{key}/": {func(f *fixture) (string, any) {
		return apitest.ID(f.team().ID), obj{"name": f.name(), "organization": f.OrgB.ID}
	}, []string{"update team"}},
	"PATCH teams/{key}/":  {renamed(teamID), []string{"update team"}},
	"DELETE teams/{key}/": {deleted(teamID), []string{"delete team"}},

	"POST tokens/":         {noKey(func(*fixture) any { return obj{"description": "t"} }), []string{"create token"}},
	"PUT tokens/{key}/":    {func(f *fixture) (string, any) { return f.token(), obj{"description": "new"} }, []string{"update token"}},
	"PATCH tokens/{key}/":  {func(f *fixture) (string, any) { return f.token(), obj{"scope": "read"} }, []string{"update token"}},
	"DELETE tokens/{key}/": {func(f *fixture) (string, any) { return f.token(), nil }, []string{"delete token"}},
	"POST users/{key}/tokens/": {func(f *fixture) (string, any) {
		return apitest.ID(f.Super.ID), obj{}
	}, []string{"create token"}},
	"POST users/{key}/personal_tokens/": {func(f *fixture) (string, any) {
		return apitest.ID(f.Super.ID), obj{}
	}, []string{"create token"}},

	"POST organizations/{key}/teams/": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"name": f.name()}
	}, []string{"create team"}},
	"POST organizations/{key}/users/": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"username": f.name(), "password": "pw"}
	}, []string{"create user", "associate user"}},
	"POST organizations/{key}/users/#associate": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"id": f.user().ID}
	}, []string{"associate user"}},
	"POST organizations/{key}/users/#disassociate": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"id": f.memberID(f.OrgA.ID), "disassociate": true}
	}, []string{"disassociate user"}},
	"POST organizations/{key}/admins/": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"id": f.user().ID}
	}, []string{"associate user"}},
	"POST teams/{key}/users/": {func(f *fixture) (string, any) {
		return apitest.ID(f.team().ID), obj{"id": f.user().ID}
	}, []string{"associate user"}},

	"POST organizations/{key}/users/associate/":  {associate(orgID), []string{"associate user", "associate user"}},
	"POST organizations/{key}/admins/associate/": {associate(orgID), []string{"associate user", "associate user"}},
	"POST teams/{key}/users/associate/":          {associate(teamID), []string{"associate user", "associate user"}},
	"POST teams/{key}/admins/associate/":         {associate(teamID), []string{"associate user", "associate user"}},

	"POST organizations/{key}/users/disassociate/":  {disassociate(orgID, rbac.OrganizationMember), []string{"disassociate user"}},
	"POST organizations/{key}/admins/disassociate/": {disassociate(orgID, rbac.OrganizationAdmin), []string{"disassociate user"}},
	"POST teams/{key}/users/disassociate/":          {disassociate(teamID, rbac.TeamMember), []string{"disassociate user"}},
	"POST teams/{key}/admins/disassociate/":         {disassociate(teamID, rbac.TeamAdmin), []string{"disassociate user"}},

	"POST role_definitions/": {noKey(func(f *fixture) any {
		return obj{"name": f.name(), "content_type": "shared.organization", "permissions": []string{"shared.view_organization"}}
	}), []string{"create role_definition"}},
	"PUT role_definitions/{key}/": {func(f *fixture) (string, any) {
		return apitest.ID(roleID(f)), obj{"name": f.name(), "permissions": []string{"shared.view_organization", "shared.change_organization"}}
	}, []string{"update role_definition"}},
	"PATCH role_definitions/{key}/":  {renamed(roleID), []string{"update role_definition"}},
	"DELETE role_definitions/{key}/": {deleted(roleID), []string{"delete role_definition"}},

	"POST role_user_assignments/": {noKey(func(f *fixture) any {
		return obj{"role_definition": f.role(rbac.PlatformAuditor), "user": f.user().ID}
	}), []string{"associate user"}},
	"DELETE role_user_assignments/{key}/": {func(f *fixture) (string, any) {
		f.memberID(f.OrgA.ID)
		return f.lastID("role_user_assignments"), nil
	}, []string{"disassociate user"}},
	"POST role_team_assignments/": {noKey(func(f *fixture) any {
		return obj{"role_definition": f.customRole().ID, "team": f.team().ID, "object_id": apitest.ID(f.OrgB.ID)}
	}), []string{"associate team"}},
	"DELETE role_team_assignments/{key}/": {func(f *fixture) (string, any) {
		if _, err := f.RBAC.AssignTeam(f.T.Context(), nil, f.customRole().ID, f.team().ID, &f.OrgB.ID); err != nil {
			f.T.Fatal(err)
		}
		return f.lastID("role_team_assignments"), nil
	}, []string{"disassociate team"}},
}

func associate(object func(*fixture) int64) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) {
		return apitest.ID(object(f)), obj{"instances": []int64{f.user().ID, f.user().ID}}
	}
}

func disassociate(object func(*fixture) int64, role string) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) {
		id, u := object(f), f.user()
		f.Assign(role, u, &id)
		return apitest.ID(id), obj{"instances": []int64{u.ID}}
	}
}

// exempt 是不需要記錄的寫入端點與原因。
var exempt = map[string]string{
	"POST session/": "延長 session 的到期時間，不是資料的變更",
}

func isWrite(method string) bool { return method != http.MethodGet }

// 每個會寫入資料的端點都要有稽核紀錄（ADR 0033）。新增端點時要在 writes 或 exempt 加上它。
func TestEveryWriteIsRecorded(t *testing.T) {
	prefixes := []string{"/api/gateway/v1/", "/api/controller/v2/", "/api/v2/"}
	found := map[string][]string{} // "<方法> <路徑>" → 提供它的前綴
	stop := endpoint.Observe(func(pattern string, methods []string) {
		for _, prefix := range prefixes {
			if path, ok := strings.CutPrefix(pattern, prefix); ok {
				for _, m := range slices.DeleteFunc(slices.Clone(methods), func(m string) bool { return !isWrite(m) }) {
					key := m + " " + strings.TrimSuffix(path, "{$}")
					found[key] = append(found[key], prefix)
				}
				return
			}
		}
		t.Errorf("endpoint %s has an unknown prefix", pattern)
	})
	defer stop()
	f := &fixture{Env: apitest.New(t)}
	stop()
	if len(found) < 30 {
		t.Fatalf("only %d write endpoints were observed", len(found))
	}

	used := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if exempt[key] != "" {
			used[key] = true
			continue
		}
		var cases []string
		for name := range writes {
			if base, _, _ := strings.Cut(name, "#"); base == key {
				cases = append(cases, name)
				used[name] = true
			}
		}
		if len(cases) == 0 {
			t.Errorf("%s (%v) has no activity stream test", key, found[key])
		}
		slices.Sort(cases)
		for _, name := range cases {
			for _, prefix := range found[key] {
				t.Run(name+" "+prefix, func(t *testing.T) {
					f.T = t
					checkWrite(t, f, prefix, key, writes[name])
				})
			}
		}
	}
	for name := range writes {
		if !used[name] {
			t.Errorf("%s is not an endpoint", name)
		}
	}
	for name := range exempt {
		if !used[name] {
			t.Errorf("exempt %s is not an endpoint", name)
		}
	}
}

func checkWrite(t *testing.T, f *fixture, prefix, endpoint string, w write) {
	t.Helper()
	key, body := w.prepare(f)
	method, path, _ := strings.Cut(endpoint, " ")
	after := f.maxID()
	rec := f.Do(&f.Super, method, prefix+strings.ReplaceAll(path, "{key}", key), body)
	if rec.Code >= 300 {
		t.Fatalf("status = %d; body = %s", rec.Code, rec.Body)
	}
	if got := f.recorded(after, f.Super.ID); !slices.Equal(got, w.want) {
		t.Errorf("activity = %v, want %v", got, w.want)
	}
}

func (f *fixture) maxID() int64 {
	f.T.Helper()
	var id int64
	if err := f.Pool.QueryRow(f.T.Context(), "SELECT COALESCE(max(id), 0) FROM activity_stream").Scan(&id); err != nil {
		f.T.Fatal(err)
	}
	return id
}

// recorded 回傳 id 大於 after 的紀錄，並確認操作者是 actor、節點是處理請求的節點。
func (f *fixture) recorded(after, actor int64) []string {
	f.T.Helper()
	rows, err := f.Pool.Query(f.T.Context(), `SELECT operation || ' ' || object_type, COALESCE(actor_id, 0), node
		FROM activity_stream WHERE id > $1 ORDER BY id`, after)
	if err != nil {
		f.T.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var what, node string
		var by int64
		if err := rows.Scan(&what, &by, &node); err != nil {
			f.T.Fatal(err)
		}
		if by != actor || node != "n" {
			f.T.Errorf("%s: actor = %d, node = %q", what, by, node)
		}
		out = append(out, what)
	}
	if err := rows.Err(); err != nil {
		f.T.Fatal(err)
	}
	return out
}

// 登入與登出不是 endpoint，另外檢查每個前綴。
func TestLoginAndLogoutAreRecorded(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	login := func(prefix string, u identity.User, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		form := url.Values{"username": {u.Username}, "password": {apitest.Password}}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, prefix+"login/", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "192.0.2.7:1234"
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		f.H.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("login = %d %s", rec.Code, rec.Body)
		}
		return rec
	}
	check := func(what string, after, actor int64, want ...string) {
		t.Helper()
		if got := f.recorded(after, actor); !slices.Equal(got, want) {
			t.Errorf("%s: activity = %v, want %v", what, got, want)
		}
	}
	for _, prefix := range []string{"/api/", "/api/controller/", "/api/gateway/v1/"} {
		after := f.maxID()
		cookie := login(prefix, f.MemberA).Result().Cookies()[0]
		check(prefix+" login", after, f.MemberA.ID, "create session")
		var addr string
		var subject int64
		if err := f.Pool.QueryRow(t.Context(), "SELECT changes->>'remote_addr', subject_user_id FROM activity_stream ORDER BY id DESC LIMIT 1").Scan(&addr, &subject); err != nil {
			t.Fatal(err)
		}
		if addr != "192.0.2.7:1234" || subject != f.MemberA.ID {
			t.Errorf("%s: remote_addr = %q, subject = %d", prefix, addr, subject)
		}

		// 重新登入時，舊的 session 等同登出。
		after = f.maxID()
		cookie = login(prefix, f.MemberA, cookie).Result().Cookies()[0]
		check(prefix+" login again", after, f.MemberA.ID, "create session", "delete session")

		after = f.maxID()
		logout := func() {
			t.Helper()
			if rec := f.Do(nil, http.MethodPost, prefix+"logout/", nil, "Cookie: "+cookie.Name+"="+cookie.Value); rec.Code != http.StatusFound {
				t.Fatalf("logout = %d", rec.Code)
			}
		}
		logout()
		check(prefix+" logout", after, f.MemberA.ID, "delete session")
		after = f.maxID()
		logout() // session 已經不存在
		check(prefix+" logout again", after, f.MemberA.ID)

		// 過期的 session 不算登出。
		cookie = login(prefix, f.MemberA).Result().Cookies()[0]
		if _, err := f.Pool.Exec(t.Context(), "UPDATE sessions SET expires = now() - interval '1 second'"); err != nil {
			t.Fatal(err)
		}
		after = f.maxID()
		logout()
		check(prefix+" expired logout", after, f.MemberA.ID)
	}
	// 登入失敗與 Basic 驗證不記錄。
	after := f.maxID()
	if rec := f.Do(nil, http.MethodPost, "/api/login/", obj{"username": "super", "password": "wrong"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong password = %d", rec.Code)
	}
	f.Do(&f.Super, http.MethodGet, "/api/v2/me/", nil)
	check("failed login", after, 0)
}

// 沒有改變任何內容的請求不記錄。
func TestNoChangeIsNotRecorded(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	tm, token := f.team(), f.token()
	role := f.customRole()
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"PATCH", "users/" + apitest.ID(f.MemberA.ID), obj{"username": "memberA"}},
		{"PATCH", "organizations/" + apitest.ID(f.OrgA.ID), obj{"name": "A"}},
		{"PATCH", "teams/" + apitest.ID(tm.ID), obj{"organization": f.OrgA.ID}},
		{"PATCH", "tokens/" + token, obj{"scope": "write"}},
		{"PATCH", "role_definitions/" + apitest.ID(role.ID), obj{"permissions": []string{"shared.view_organization"}}},
		{"POST", "organizations/" + apitest.ID(f.OrgA.ID) + "/users", obj{"id": f.MemberA.ID}},
		{"POST", "organizations/" + apitest.ID(f.OrgA.ID) + "/users", obj{"id": f.Outsider.ID, "disassociate": true}},
		{"POST", "role_user_assignments", obj{"role_definition": f.role(rbac.PlatformAuditor), "user": f.Auditor.ID}},
		{"PATCH", "users/" + apitest.ID(f.Auditor.ID), obj{"is_system_auditor": true}},
	} {
		after := f.maxID()
		if rec := f.Do(&f.Super, c.method, "/api/v2/"+c.path+"/", c.body); rec.Code >= 300 {
			t.Errorf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
		if got := f.recorded(after, f.Super.ID); len(got) != 0 {
			t.Errorf("%s %s: activity = %v", c.method, c.path, got)
		}
	}
}

// 紀錄寫不進去時，變更也失敗。
func TestWriteFailsWithoutActivity(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	o, tm, u, role, token := f.org(), f.team(), f.user(), f.customRole(), f.token()
	if _, err := f.Pool.Exec(t.Context(), "ALTER TABLE activity_stream ADD CONSTRAINT broken CHECK (false) NOT VALID"); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var s string
		err := f.Pool.QueryRow(t.Context(), `SELECT concat_ws('|',
			(SELECT string_agg(u::text, ',' ORDER BY id) FROM users u), (SELECT string_agg(o::text, ',' ORDER BY id) FROM organizations o),
			(SELECT string_agg(x::text, ',' ORDER BY id) FROM teams x), (SELECT string_agg(r::text, ',' ORDER BY id) FROM role_definitions r),
			(SELECT string_agg(x::text, ',' ORDER BY id) FROM tokens x), (SELECT string_agg(a::text, ',' ORDER BY id) FROM role_user_assignments a),
			(SELECT count(*) FROM sessions))`).Scan(&s)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := snapshot()
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "v2/users/", obj{"username": "n", "password": "pw"}},
		{"PATCH", "v2/users/" + apitest.ID(u.ID) + "/", obj{"password": "new"}},
		{"DELETE", "v2/users/" + apitest.ID(u.ID) + "/", nil},
		{"POST", "v2/organizations/", obj{"name": "n"}},
		{"PATCH", "v2/organizations/" + apitest.ID(o.ID) + "/", obj{"name": "n"}},
		{"DELETE", "v2/organizations/" + apitest.ID(o.ID) + "/", nil},
		{"POST", "v2/teams/", obj{"name": "n", "organization": o.ID}},
		{"DELETE", "v2/teams/" + apitest.ID(tm.ID) + "/", nil},
		{"POST", "v2/organizations/" + apitest.ID(o.ID) + "/users/", obj{"id": u.ID}},
		{"POST", "v2/organizations/" + apitest.ID(f.OrgA.ID) + "/users/", obj{"id": f.MemberA.ID, "disassociate": true}},
		{"PATCH", "v2/role_definitions/" + apitest.ID(role.ID) + "/", obj{"name": "n"}},
		{"DELETE", "v2/role_definitions/" + apitest.ID(role.ID) + "/", nil},
		{"POST", "v2/tokens/", obj{}},
		{"DELETE", "v2/tokens/" + token + "/", nil},
		{"POST", "login/", obj{"username": "super", "password": apitest.Password}},
	} {
		if rec := f.Do(&f.Super, c.method, "/api/"+c.path, c.body); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
		if got := snapshot(); got != before {
			t.Fatalf("%s %s changed data without activity:\n%s\n%s", c.method, c.path, before, got)
		}
	}
}

// 重設別人的密碼時撤銷的 token 各有一筆紀錄。
func TestPasswordResetRecordsTokens(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	tokens := auth.NewTokens(f.Pool, f.Settings)
	for range 2 {
		if _, _, err := tokens.Create(t.Context(), &auth.Identity{User: f.MemberA}, auth.ScopeRead, "ci"); err != nil {
			t.Fatal(err)
		}
	}
	after := f.maxID()
	apitest.Want(t, f.Do(&f.Super, "PATCH", "/api/v2/users/"+strconv.FormatInt(f.MemberA.ID, 10)+"/", obj{"password": "new"}), http.StatusOK)
	if got, want := f.recorded(after, f.Super.ID), []string{"update user", "delete token", "delete token"}; !slices.Equal(got, want) {
		t.Errorf("activity = %v, want %v", got, want)
	}
}
