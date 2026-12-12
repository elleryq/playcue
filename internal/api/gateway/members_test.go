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

	// 對象在等待期間被刪除：與不存在相同。
	for _, del := range []struct {
		sql    string
		status int
	}{{"DELETE FROM users WHERE username = 'u'", http.StatusBadRequest}, {"DELETE FROM organizations WHERE name = 'A'", http.StatusNotFound}} {
		tx, err := e.Pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), del.sql); err != nil {
			t.Fatal(err)
		}
		target := u.ID
		if del.status == http.StatusNotFound {
			target = e.Outsider.ID
		}
		done := e.Async(&e.Super, http.MethodPost, path, instances(target))
		e.WaitForLockWaiters(1)
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		want(t, e.Await(done), del.status)
	}
}
