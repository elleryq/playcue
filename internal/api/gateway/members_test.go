package gateway_test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

type obj = map[string]any

// instances 是 associate／disassociate 的內容。
func instances(ids ...any) obj { return obj{"instances": append([]any{}, ids...)} }

func members(t *testing.T, e *env, path string) []string {
	t.Helper()
	return names(t, want(t, e.Do(&e.Super, http.MethodGet, path+"?order_by=username", nil), http.StatusOK), "username")
}

func TestMembers(t *testing.T) {
	e := newEnv(t)
	tm := e.Team("T", e.OrgA)
	u1, u2 := e.User("u1", false), e.User("u2", false)
	org, team := v1+"organizations/"+id(e.OrgA.ID)+"/", v1+"teams/"+id(tm.ID)+"/"
	for _, c := range []struct {
		parent, path, role string
		object             int64
		before             []string
	}{
		{org, "users", rbac.OrganizationMember, e.OrgA.ID, []string{"memberA"}},
		{org, "admins", rbac.OrganizationAdmin, e.OrgA.ID, []string{"adminA"}},
		{team, "users", rbac.TeamMember, tm.ID, []string{}},
		{team, "admins", rbac.TeamAdmin, tm.ID, []string{}},
	} {
		t.Run(c.parent+c.path, func(t *testing.T) {
			path := c.parent + c.path + "/"
			m := want(t, e.Do(&e.Super, http.MethodGet, c.parent, nil), http.StatusOK)
			if m["related"].(obj)[c.path] != path {
				t.Errorf("related = %v", m["related"])
			}
			check := func(want []string) {
				t.Helper()
				if got := members(t, e, path); len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
					t.Errorf("members = %v, want %v", got, want)
				}
			}
			check(c.before)
			// 重複的 id 與已經是成員的使用者都可以。
			for range 2 {
				want(t, e.Do(&e.AdminA, http.MethodPost, path+"associate/", instances(u2.ID, u1.ID, id(u2.ID))), http.StatusNoContent)
			}
			check(append(append([]string{}, c.before...), "u1", "u2"))
			rd, err := e.RBAC.GetRoleDefinitionByName(t.Context(), c.role)
			if err != nil {
				t.Fatal(err)
			}
			m = want(t, e.Do(&e.Super, http.MethodGet, v1+"role_user_assignments/?user="+id(u1.ID)+"&role_definition="+id(rd.ID)+"&object_id="+id(c.object), nil), http.StatusOK)
			if m["count"] != 1.0 {
				t.Errorf("assignments = %v", m)
			}
			want(t, e.Do(&e.AdminA, http.MethodPost, path+"disassociate/", instances(u1.ID, u2.ID)), http.StatusNoContent)
			check(c.before)
			// 列表本身沒有 POST，associate 只有 POST。
			want(t, e.Do(&e.Super, http.MethodPost, path, obj{"id": u1.ID}), http.StatusMethodNotAllowed)
			want(t, e.Do(&e.Super, http.MethodGet, path+"associate/", nil), http.StatusMethodNotAllowed)
		})
	}
}

func TestMemberErrors(t *testing.T) {
	e := newEnv(t)
	e.Setting("ORG_ADMINS_CAN_SEE_ALL_USERS", false)
	path := v1 + "organizations/" + id(e.OrgA.ID) + "/users/"
	outsider := id(e.Outsider.ID)
	const missing = `\" - object does not exist."]}`
	const notMember = `\" - object does not exist or is not associated with parent object."]}`
	for _, c := range []struct {
		action string
		u      identity.User
		body   any
		status int
		want   string
	}{
		{"associate", e.Super, obj{}, 400, `{"instances":["This field is required."]}`},
		{"associate", e.Super, obj{"instances": nil}, 400, `{"instances":["This field may not be null."]}`},
		{"associate", e.Super, obj{"instances": 1}, 400, `{"instances":["Expected a list of items but got type \"int\"."]}`},
		{"associate", e.Super, instances(), 400, `{"instances":["Please pass in one or more instances to associate"]}`},
		{"disassociate", e.Super, instances(), 400, `{"instances":["Please pass in one or more instances to disassociate"]}`},
		{"associate", e.Super, instances("x"), 400, `{"instances":["Incorrect type. Expected pk value, received str."]}`},
		{"associate", e.Super, instances(e.Outsider.ID, 999), 400, `{"instances":["Invalid pk \"999` + missing},
		{"associate", e.AdminA, instances(e.Outsider.ID), 400, `{"instances":["Invalid pk \"` + outsider + missing},
		{"disassociate", e.Super, instances(e.MemberA.ID, e.Outsider.ID), 400, `{"instances":["Invalid pk \"` + outsider + notMember},
		// 權限先於內容。
		{"associate", e.MemberA, obj{}, 403, ""},
		{"disassociate", e.MemberA, instances(e.MemberA.ID), 403, ""},
		{"associate", e.Auditor, instances(999), 403, ""},
		{"associate", e.Outsider, instances(e.Outsider.ID), 404, ""},
	} {
		rec := e.Do(&c.u, http.MethodPost, path+c.action+"/", c.body)
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != c.status || c.want != "" && got != c.want {
			t.Errorf("%s %s %v = %d %s, want %d %s", c.u.Username, c.action, c.body, rec.Code, got, c.status, c.want)
		}
	}
	// 有一個失敗時全部不變。
	if got := members(t, e, path); !reflect.DeepEqual(got, []string{"memberA"}) {
		t.Errorf("members = %v", got)
	}
	want(t, e.Do(nil, http.MethodPost, path+"associate/", instances(1)), http.StatusUnauthorized)

	e.Setting("MANAGE_ORGANIZATION_AUTH", false)
	want(t, e.Do(&e.AdminA, http.MethodPost, path+"disassociate/", instances(e.MemberA.ID)), http.StatusForbidden)
}

// 對象的限制同 ADR 0029：其他組織的成員不能加入，同一個請求中的其他人也不加入。
func TestMemberAssociateIsAtomic(t *testing.T) {
	e := newEnv(t)
	memberB, free := e.User("memberB", false), e.User("free", false)
	e.Assign(rbac.OrganizationMember, memberB, &e.OrgB.ID)
	path := v1 + "organizations/" + id(e.OrgA.ID) + "/users/"
	want(t, e.Do(&e.AdminA, http.MethodPost, path+"associate/", instances(free.ID, memberB.ID)), http.StatusForbidden)
	if got := members(t, e, path); !reflect.DeepEqual(got, []string{"memberA"}) {
		t.Errorf("members = %v", got)
	}

	// 撤銷包含自己時，結果不受順序影響。
	admins := v1 + "organizations/" + id(e.OrgA.ID) + "/admins/"
	want(t, e.Do(&e.AdminA, http.MethodPost, admins+"associate/", instances(free.ID)), http.StatusNoContent)
	want(t, e.Do(&e.AdminA, http.MethodPost, admins+"disassociate/", instances(e.AdminA.ID, free.ID)), http.StatusNoContent)
	if got := members(t, e, admins); len(got) != 0 {
		t.Errorf("admins = %v", got)
	}
}

func TestMemberOptions(t *testing.T) {
	e := newEnv(t)
	path := v1 + "organizations/" + id(e.OrgA.ID) + "/users/"
	for _, c := range []struct {
		u  identity.User
		ok bool
	}{{e.AdminA, true}, {e.MemberA, false}} {
		m := want(t, e.Do(&c.u, http.MethodOptions, path+"associate/", nil), http.StatusOK)
		actions, _ := m["actions"].(obj)
		if post, _ := actions["POST"].(obj); (post["instances"] != nil) != c.ok {
			t.Errorf("%s: OPTIONS = %v", c.u.Username, m)
		}
	}
	want(t, e.Do(&e.Outsider, http.MethodOptions, path+"associate/", nil), http.StatusNotFound)
}

// 等待鎖之後以最新的權限與使用者檢查。
func TestMemberRecheckedUnderLock(t *testing.T) {
	e := newEnv(t)
	u := e.User("u", false)
	path := v1 + "organizations/" + id(e.OrgA.ID) + "/users/associate/"

	release := e.LockUsers(e.AdminA.ID)
	done := e.Async(&e.AdminA, http.MethodPost, path, instances(u.ID))
	e.WaitForLockWaiters(1)
	if _, err := e.Pool.Exec(t.Context(), "DELETE FROM role_user_assignments WHERE user_id = $1", e.AdminA.ID); err != nil {
		t.Fatal(err)
	}
	release()
	want(t, e.Await(done), http.StatusForbidden)
}

// 等待鎖的期間使用者或父物件被刪除：與一開始就不存在時相同。
func TestMemberDeletedWhileWaiting(t *testing.T) {
	for _, action := range []string{"associate", "disassociate"} {
		for _, c := range []struct {
			sql    string
			status int
		}{
			{"DELETE FROM users WHERE username = 'u'", http.StatusBadRequest},
			{"DELETE FROM organizations WHERE name = 'A'", http.StatusNotFound},
		} {
			t.Run(action+" "+c.sql, func(t *testing.T) {
				e := newEnv(t)
				u := e.User("u", false)
				if action == "disassociate" {
					e.Assign(rbac.OrganizationMember, u, &e.OrgA.ID)
				}
				tx, err := e.Pool.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(t.Context()) }()
				if _, err := tx.Exec(t.Context(), c.sql); err != nil {
					t.Fatal(err)
				}
				path := v1 + "organizations/" + id(e.OrgA.ID) + "/users/" + action + "/"
				// adminA 的權限來自這個組織：組織被刪除時仍是 404，不是 403。
				done := e.Async(&e.AdminA, http.MethodPost, path, instances(u.ID))
				e.WaitForLockWaiters(1)
				if err := tx.Commit(t.Context()); err != nil {
					t.Fatal(err)
				}
				got := e.Await(done)
				want(t, got, c.status)
				if c.status == http.StatusBadRequest {
					if again := e.Do(&e.AdminA, http.MethodPost, path, instances(u.ID)); again.Body.String() != got.Body.String() {
						t.Errorf("body = %s, want %s", got.Body, again.Body)
					}
				}
			})
		}
	}
}

// 加入成員時同時修改組織的名稱：改名者就是 actor，兩個請求都要成功（鎖的順序，ADR 0031）。
func TestMemberAssociateWhileRenaming(t *testing.T) {
	e := newEnv(t)
	u := e.User("u", false)
	path := v1 + "organizations/" + id(e.OrgA.ID) + "/"
	release := e.LockUsers(u.ID)
	// 依 id 的順序先鎖住 adminA，再等 u。
	associate := e.Async(&e.AdminA, http.MethodPost, path+"users/associate/", instances(u.ID))
	e.WaitForLockWaiters(1)
	rename := e.Async(&e.AdminA, http.MethodPatch, path, obj{"name": "A2"})
	e.WaitForLockWaiters(2)
	release()
	want(t, e.Await(associate), http.StatusNoContent)
	want(t, e.Await(rename), http.StatusOK)
}

// 移除多個成員時同時刪除父物件：兩邊刪除同一批指派的順序不同，不能 deadlock。
func TestMemberDisassociateWhileDeleting(t *testing.T) {
	e := newEnv(t)
	tm := e.Team("T", e.OrgA)
	u1, u2, u3 := e.User("u1", false), e.User("u2", false), e.User("u3", false)
	for _, c := range []struct {
		path, role string
		object     int64
	}{
		{"teams/" + id(tm.ID) + "/", rbac.TeamMember, tm.ID},
		{"organizations/" + id(e.OrgB.ID) + "/", rbac.OrganizationMember, e.OrgB.ID},
	} {
		for _, u := range []identity.User{u1, u2, u3} {
			e.Assign(c.role, u, &c.object)
		}
		// 擋住 u2 的指派：刪除父物件時，刪了 u1 的指派後等在這裡。
		tx, err := e.Pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(t.Context()) }() // commit 之後沒有作用
		if _, err := tx.Exec(t.Context(), "SELECT 1 FROM role_user_assignments WHERE user_id = $1 FOR UPDATE", u2.ID); err != nil {
			t.Fatal(err)
		}
		del := e.Async(&e.Super, http.MethodDelete, v1+c.path, nil)
		e.WaitForLockWaiters(1)
		remove := e.Async(&e.Super, http.MethodPost, v1+c.path+"users/disassociate/", instances(u3.ID, u1.ID))
		e.WaitForLockWaiters(2)
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		want(t, e.Await(del), http.StatusNoContent)
		want(t, e.Await(remove), http.StatusNotFound)
	}
}

// 只有 Team Admin、不是組織成員的使用者看不到隊員，但可以移除；加入時仍要看得到（同 DAB）。
func TestMemberRemoveInvisible(t *testing.T) {
	e := newEnv(t)
	tm := e.Team("T", e.OrgA)
	lead, u := e.User("lead", false), e.User("u", false)
	e.Assign(rbac.TeamAdmin, lead, &tm.ID)
	for _, c := range []struct{ path, role string }{{"users", rbac.TeamMember}, {"admins", rbac.TeamAdmin}} {
		e.Assign(c.role, u, &tm.ID)
		path := v1 + "teams/" + id(tm.ID) + "/" + c.path + "/"
		for _, name := range names(t, want(t, e.Do(&lead, http.MethodGet, path, nil), http.StatusOK), "username") {
			if name == "u" {
				t.Error("u is visible; the test needs an invisible member")
			}
		}
		want(t, e.Do(&lead, http.MethodPost, path+"disassociate/", instances(u.ID)), http.StatusNoContent)
		for _, name := range members(t, e, path) {
			if name == "u" {
				t.Errorf("%s: u is still a member", c.path)
			}
		}
		want(t, e.Do(&lead, http.MethodPost, path+"associate/", instances(u.ID)), http.StatusBadRequest)
	}
}

func TestMemberLimit(t *testing.T) {
	e := newEnv(t)
	path := v1 + "organizations/" + id(e.OrgA.ID) + "/users/"
	ids := make([]any, 1001)
	for i := range ids {
		ids[i] = e.Outsider.ID
	}
	want(t, e.Do(&e.Super, http.MethodPost, path+"associate/", instances(ids[1:]...)), http.StatusNoContent)
	for _, action := range []string{"associate", "disassociate"} {
		rec := e.Do(&e.Super, http.MethodPost, path+action+"/", instances(ids...))
		want(t, rec, http.StatusBadRequest)
		if got := strings.TrimSpace(rec.Body.String()); got != `{"instances":["Ensure this field has no more than 1000 elements."]}` {
			t.Errorf("%s: body = %s", action, got)
		}
	}
}
