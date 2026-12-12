package controller_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// members 回傳成員子端點列出的使用者（以 superuser 讀取）。
func members(t *testing.T, e *apitest.Env, path string) []string {
	t.Helper()
	return names(t, want(t, e.Do(&e.Super, http.MethodGet, path, nil), http.StatusOK), "username")
}

func TestMemberAssociate(t *testing.T) {
	e := apitest.New(t)
	tm := e.Team("T", e.OrgA)
	memberB := e.User("memberB", false)
	e.Assign(rbac.OrganizationMember, memberB, &e.OrgB.ID)
	org := v2 + "organizations/" + id(e.OrgA.ID) + "/"
	team := v2 + "teams/" + id(tm.ID) + "/users/"
	post := func(u identity.User, path string, target int64, status int) map[string]any {
		t.Helper()
		return want(t, e.Do(&u, http.MethodPost, path, map[string]any{"id": target}), status)
	}
	remove := func(u identity.User, path string, target int64, status int) {
		t.Helper()
		want(t, e.Do(&u, http.MethodPost, path, map[string]any{"id": target, "disassociate": true}), status)
	}
	check := func(path string, users ...string) {
		t.Helper()
		if got := members(t, e, path); !reflect.DeepEqual(got, users) {
			t.Errorf("%s = %v, want %v", path, got, users)
		}
	}

	// 指派與撤銷都可以重複。
	for range 2 {
		post(e.AdminA, org+"users/", e.Outsider.ID, http.StatusNoContent)
	}
	check(org+"users/", "memberA", "outsider")
	post(e.AdminA, org+"admins/", e.Outsider.ID, http.StatusNoContent)
	check(org+"admins/", "adminA", "outsider")
	// 成員與管理者是不同的指派，撤銷其中一個不影響另一個。
	for range 2 {
		remove(e.AdminA, org+"admins/", e.Outsider.ID, http.StatusNoContent)
	}
	check(org+"admins/", "adminA")
	check(org+"users/", "memberA", "outsider")
	post(e.AdminA, team, e.MemberA.ID, http.StatusNoContent)
	check(team, "memberA")

	// 沒有權限。
	if m := post(e.MemberA, org+"users/", e.MemberA.ID, http.StatusForbidden); m["detail"] != denied {
		t.Errorf("forbidden = %v", m)
	}
	post(e.MemberA, org+"admins/", e.MemberA.ID, http.StatusForbidden)
	remove(e.MemberA, org+"users/", e.MemberA.ID, http.StatusForbidden) // 不能自行退出
	remove(e.MemberA, team, e.MemberA.ID, http.StatusForbidden)
	post(e.AdminA, v2+"organizations/"+id(e.OrgB.ID)+"/users/", e.MemberA.ID, http.StatusNotFound)

	// 組織管理者不能把其他組織的使用者、superuser、稽核者加入組織，但可以加入團隊。
	for _, u := range []identity.User{memberB, e.Super, e.Auditor} {
		post(e.AdminA, org+"users/", u.ID, http.StatusForbidden)
		post(e.AdminA, org+"admins/", u.ID, http.StatusForbidden)
	}
	post(e.AdminA, team, memberB.ID, http.StatusNoContent)
	check(team, "memberA", "memberB")
	// 同時屬於其他組織的使用者，可以移出自己的組織。
	post(e.Super, org+"users/", memberB.ID, http.StatusNoContent)
	remove(e.AdminA, org+"users/", memberB.ID, http.StatusNoContent)
	check(org+"users/", "memberA", "outsider")
	check(v2+"organizations/"+id(e.OrgB.ID)+"/users/", "memberB")

	// 使用者不存在或看不到時 400，與是否存在無關。
	e.Setting("ORG_ADMINS_CAN_SEE_ALL_USERS", false)
	hidden := e.User("hidden", false)
	for _, target := range []int64{hidden.ID, 9999} {
		m := post(e.AdminA, org+"users/", target, http.StatusBadRequest)
		if m["detail"] != "User matching query does not exist." {
			t.Errorf("target %d = %v", target, m)
		}
	}

	// 在 B 只是成員：看得到 B，但不能指派或撤銷 B 的角色。
	e.Assign(rbac.OrganizationMember, e.AdminA, &e.OrgB.ID)
	for _, p := range []string{"users/", "admins/"} {
		post(e.AdminA, v2+"organizations/"+id(e.OrgB.ID)+"/"+p, e.MemberA.ID, http.StatusForbidden)
		remove(e.AdminA, v2+"organizations/"+id(e.OrgB.ID)+"/"+p, e.MemberA.ID, http.StatusForbidden)
	}

	e.Setting("MANAGE_ORGANIZATION_AUTH", false)
	post(e.AdminA, org+"users/", e.MemberA.ID, http.StatusForbidden)
	remove(e.AdminA, team, e.MemberA.ID, http.StatusForbidden)
	remove(e.Super, team, e.MemberA.ID, http.StatusNoContent)

	// created_by 是發出請求的使用者。
	var n int
	err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM role_user_assignments WHERE user_id = $1 AND created_by_id = $2",
		e.Outsider.ID, e.AdminA.ID).Scan(&n)
	if err != nil || n != 1 {
		t.Errorf("assignments created by adminA = %d, %v", n, err)
	}
}

func TestMemberCreate(t *testing.T) {
	e := apitest.New(t)
	tm := e.Team("T", e.OrgA)
	teamAdmin := e.User("teamAdmin", false)
	e.Assign(rbac.TeamAdmin, teamAdmin, &tm.ID)
	org := v2 + "organizations/" + id(e.OrgA.ID) + "/"
	team := v2 + "teams/" + id(tm.ID) + "/users/"
	body := func(name string, extra ...string) map[string]any {
		b := map[string]any{"username": name, "password": "p"}
		for _, k := range extra {
			b[k] = true
		}
		return b
	}
	exists := func(name string) bool {
		t.Helper()
		var n int
		if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM users WHERE username = $1", name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}

	rec := e.Do(&e.AdminA, http.MethodPost, org+"users/", body("carol"))
	m := want(t, rec, http.StatusCreated)
	if m["username"] != "carol" || rec.Header().Get("Location") != v2+"users/"+id(int64(m["id"].(float64)))+"/" {
		t.Errorf("created = %v", m)
	}
	if _, err := e.IDs.Authenticate(t.Context(), "carol", "p"); err != nil {
		t.Errorf("password: %v", err)
	}
	want(t, e.Do(&e.AdminA, http.MethodPost, org+"admins/", body("dave")), http.StatusCreated)
	want(t, e.Do(&e.AdminA, http.MethodPost, team, body("erin")), http.StatusCreated)
	for path, users := range map[string][]string{
		org + "users/": {"carol", "memberA"}, org + "admins/": {"adminA", "dave"}, team: {"erin"},
	} {
		if got := members(t, e, path); !reflect.DeepEqual(got, users) {
			t.Errorf("%s = %v, want %v", path, got, users)
		}
	}

	// 是 A 的管理者（可以建立使用者），但在 B 只是成員：不能在 B 建立。
	e.Assign(rbac.OrganizationMember, e.AdminA, &e.OrgB.ID)
	orgB := v2 + "organizations/" + id(e.OrgB.ID) + "/"
	for path, ok := range map[string]bool{org + "users/": true, org + "admins/": true, orgB + "users/": false, orgB + "admins/": false} {
		m := want(t, e.Do(&e.AdminA, http.MethodOptions, path, nil), http.StatusOK)
		actions, _ := m["actions"].(map[string]any)
		if _, post := actions["POST"]; post != ok {
			t.Errorf("OPTIONS %s lists POST = %v, want %v", path, post, ok)
		}
	}

	// 欄位驗證先於權限；沒有權限時不會留下使用者。
	want(t, e.Do(&e.MemberA, http.MethodPost, org+"users/", map[string]any{"username": "bad name"}), http.StatusBadRequest)
	for _, c := range []struct {
		u    identity.User
		path string
		body map[string]any
	}{
		{e.MemberA, org + "users/", body("x")},
		{e.AdminA, orgB + "users/", body("x")},
		{e.AdminA, orgB + "admins/", body("x")},
		// 帳號重複在權限之後檢查，不透露帳號是否存在。
		{e.MemberA, org + "users/", body("outsider")},
		{teamAdmin, team, body("x")}, // 不是任何組織的管理者，不能建立使用者
		{e.AdminA, org + "users/", body("x", "is_superuser")},
		{e.AdminA, org + "users/", body("x", "is_system_auditor")},
	} {
		if m := want(t, e.Do(&c.u, http.MethodPost, c.path, c.body), http.StatusForbidden); m["detail"] != denied {
			t.Errorf("%s %v = %v", c.path, c.body, m)
		}
	}
	if exists("x") {
		t.Error("user x was created without permission")
	}
	m = want(t, e.Do(&e.Super, http.MethodPost, org+"users/", body("frank", "is_superuser", "is_system_auditor")), http.StatusCreated)
	if m["is_superuser"] != true || m["is_system_auditor"] != true {
		t.Errorf("created by super = %v", m)
	}

	// 指派失敗時使用者也不會留下。
	if _, err := e.Pool.Exec(t.Context(), `CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected failure'; END $$;
		CREATE TRIGGER fail BEFORE INSERT ON role_user_assignments FOR EACH ROW EXECUTE FUNCTION fail()`); err != nil {
		t.Fatal(err)
	}
	want(t, e.Do(&e.AdminA, http.MethodPost, org+"users/", body("x")), http.StatusInternalServerError)
	if exists("x") {
		t.Error("user x remains after the assignment failed")
	}
}

// 兩個組織的管理者同時把同一個使用者加入各自的組織：後取得鎖的請求看得到前一個的結果。
func TestMemberAssociateConcurrently(t *testing.T) {
	e := apitest.New(t)
	adminB := e.User("adminB", false)
	e.Assign(rbac.OrganizationAdmin, adminB, &e.OrgB.ID)
	release := e.LockUsers(e.Outsider.ID)
	body := map[string]any{"id": e.Outsider.ID}
	a := e.Async(&e.AdminA, http.MethodPost, v2+"organizations/"+id(e.OrgA.ID)+"/users/", body)
	b := e.Async(&adminB, http.MethodPost, v2+"organizations/"+id(e.OrgB.ID)+"/users/", body)
	e.WaitForLockWaiters(2)
	release()
	codes := []int{e.Await(a).Code, e.Await(b).Code}
	if codes[0]+codes[1] != http.StatusNoContent+http.StatusForbidden {
		t.Errorf("status = %v, want one 204 and one 403", codes)
	}
}

// 交易中以鎖住後的內容重新檢查：等鎖期間 actor 失去管理者，或對象被升為 superuser（對象取得其他組織的權限見
// TestMemberAssociateConcurrently）。
func TestMemberRecheckedUnderLock(t *testing.T) {
	for _, c := range []struct {
		name, sql  string
		user       func(e *apitest.Env) int64
		disassoc   bool
		create     bool
		wantMember bool
	}{
		{name: "actor loses admin", sql: "DELETE FROM role_user_assignments WHERE user_id = $1", user: adminID},
		{name: "target promoted", sql: "UPDATE users SET is_superuser = true WHERE id = $1", user: outsiderID},
		{name: "disassociate after losing admin", sql: "DELETE FROM role_user_assignments WHERE user_id = $1", user: adminID, disassoc: true, wantMember: true},
		{name: "create after losing admin", sql: "DELETE FROM role_user_assignments WHERE user_id = $1", user: adminID, create: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := apitest.New(t)
			ctx := t.Context()
			if c.disassoc {
				e.Assign(rbac.OrganizationMember, e.Outsider, &e.OrgA.ID)
			}
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = ANY ($1) ORDER BY id FOR UPDATE", []int64{e.AdminA.ID, e.Outsider.ID}); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, c.sql, c.user(e)); err != nil {
				t.Fatal(err)
			}
			body := map[string]any{"id": e.Outsider.ID}
			if c.disassoc {
				body["disassociate"] = true
			}
			if c.create {
				body = map[string]any{"username": "x", "password": "p"}
			}
			path := v2 + "organizations/" + id(e.OrgA.ID) + "/users/"
			done := e.Async(&e.AdminA, http.MethodPost, path, body)
			e.WaitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			want(t, e.Await(done), http.StatusForbidden)
			users := []string{"memberA"}
			if c.wantMember {
				users = append(users, "outsider")
			}
			if got := members(t, e, path); !reflect.DeepEqual(got, users) {
				t.Errorf("members = %v, want %v", got, users)
			}
		})
	}
}

// 等鎖期間使用者或父物件被刪除：狀態碼與一開始就不存在時相同。
func TestMemberDeletedWhileWaiting(t *testing.T) {
	for _, c := range []struct {
		name     string
		org      bool // 刪除組織，否則刪除使用者
		disassoc bool
		create   bool
		status   int
		detail   string
	}{
		{name: "associate, user deleted", status: http.StatusBadRequest, detail: "User matching query does not exist."},
		{name: "disassociate, user deleted", disassoc: true, status: http.StatusBadRequest, detail: "User matching query does not exist."},
		{name: "associate, organization deleted", org: true, status: http.StatusNotFound, detail: "Not found."},
		{name: "create, organization deleted", org: true, create: true, status: http.StatusNotFound, detail: "Not found."},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := apitest.New(t)
			ctx := t.Context()
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = ANY ($1) ORDER BY id FOR UPDATE", []int64{e.Super.ID, e.Outsider.ID}); err != nil {
				t.Fatal(err)
			}
			body := map[string]any{"id": e.Outsider.ID}
			if c.disassoc {
				body["disassociate"] = true
			}
			if c.create {
				body = map[string]any{"username": "x", "password": "p"}
			}
			done := e.Async(&e.Super, http.MethodPost, v2+"organizations/"+id(e.OrgB.ID)+"/users/", body)
			e.WaitForLockWaiters(1)
			// 請求已讀取組織與使用者、正在等鎖時才刪除。
			sql, target := "DELETE FROM users WHERE id = $1", e.Outsider.ID
			if c.org {
				sql, target = "DELETE FROM organizations WHERE id = $1", e.OrgB.ID
			}
			if _, err := tx.Exec(ctx, sql, target); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if m := want(t, e.Await(done), c.status); m["detail"] != c.detail {
				t.Errorf("body = %v, want detail %q", m, c.detail)
			}
			var n int
			if err := e.Pool.QueryRow(ctx, "SELECT count(*) FROM users WHERE username = 'x'").Scan(&n); err != nil || n != 0 {
				t.Errorf("user x remains: %d, %v", n, err)
			}
		})
	}
}

func adminID(e *apitest.Env) int64    { return e.AdminA.ID }
func outsiderID(e *apitest.Env) int64 { return e.Outsider.ID }
