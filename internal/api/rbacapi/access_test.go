package rbacapi_test

import (
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// results 回傳列表的內容，依 key 的值對應。
func results(m obj, key string) map[string]obj {
	out := map[string]obj{}
	for _, r := range m["results"].([]any) {
		out[r.(obj)[key].(string)] = r.(obj)
	}
	return out
}

// roles 回傳 object_role_assignments 或 intermediary_roles 的「type 角色名稱」。
func roles(v any) []string {
	out := []string{}
	for _, r := range v.([]any) {
		out = append(out, r.(obj)["type"].(string)+" "+r.(obj)["role_definition"].(obj)["name"].(string))
	}
	return out
}

func TestAccessLists(t *testing.T) {
	for _, prefix := range []string{v2, gateway} {
		t.Run(prefix, func(t *testing.T) {
			e := newEnv(t)
			// 組織 B 的團隊 TB 在 A 上有角色；inTB 是成員，adminB 經由組織 B 的 member_team 也是。
			adminB, inTB := e.User("adminB", false), e.User("inTB", false)
			tb, ta := e.Team("TB", e.OrgB), e.Team("TA", e.OrgA)
			viewer := e.custom("Viewer", rbac.ViewOrganization)
			if _, err := e.RBAC.AssignTeam(t.Context(), nil, viewer, tb.ID, &e.OrgA.ID); err != nil {
				t.Fatal(err)
			}
			e.Assign(rbac.OrganizationAdmin, adminB, &e.OrgB.ID)
			e.Assign(rbac.TeamMember, inTB, &tb.ID)
			orgPath := func(slug string) string { return prefix + "role_user_access/" + slug + "/" + id(e.OrgA.ID) + "/" }

			// 看得到組織就看得到所有能存取的使用者，包括看不到的 inTB、adminB。
			e.Setting("ORG_ADMINS_CAN_SEE_ALL_USERS", false)
			rec := e.Do(&e.MemberA, http.MethodGet, orgPath("shared.organization"), nil)
			got := results(want(t, rec, http.StatusOK), "username")
			wantRoles := map[string][]string{
				"super": {}, "auditor": {"global Platform Auditor"},
				"adminA": {"direct Organization Admin"}, "memberA": {"direct Organization Member"},
				"inTB": {"team Team Member"}, "adminB": {"indirect Organization Admin"},
			}
			if len(got) != len(wantRoles) {
				t.Errorf("users = %v", got)
			}
			for name, w := range wantRoles {
				if got[name] == nil || !reflect.DeepEqual(roles(got[name]["object_role_assignments"]), w) {
					t.Errorf("%s = %v, want %v", name, got[name], w)
				}
			}
			u := got["inTB"]
			details := orgPath("shared.organization") + id(inTB.ID) + "/"
			if u["url"] != prefix+"users/"+id(inTB.ID)+"/" || !reflect.DeepEqual(u["related"], obj{"details": details}) {
				t.Errorf("inTB = %v", u)
			}
			if r := u["object_role_assignments"].([]any)[0].(obj)["role_definition"].(obj); r["url"] != prefix+"role_definitions/"+id(e.role(rbac.TeamMember))+"/" {
				t.Errorf("role_definition = %v", r)
			}
			if k := firstKeys(t, rec.Body.String()); k != "id,url,related,username,is_superuser,first_name,last_name,object_role_assignments" {
				t.Errorf("keys = %s", k)
			}

			// permission 的 slug；篩選、排序與分頁。
			m := e.do(e.MemberA, http.MethodGet, orgPath("shared.change_organization")+"?is_superuser=false", nil, http.StatusOK)
			if got := results(m, "username"); len(got) != 1 || got["adminA"] == nil {
				t.Errorf("change_organization = %v", m)
			}
			if d := results(m, "username")["adminA"]["related"].(obj)["details"]; d != orgPath("shared.organization")+id(e.AdminA.ID)+"/" {
				t.Errorf("details = %v", d)
			}
			m = e.do(e.MemberA, http.MethodGet, orgPath("shared.organization")+"?order_by=-id&page_size=1&page=2", nil, http.StatusOK)
			if m["count"] != 6.0 || results(m, "username")["adminB"] == nil {
				t.Errorf("page = %v", m)
			}
			// 不能以列表沒有輸出的欄位探測看不到的使用者。
			for _, q := range []string{"email__startswith=a", "created_by=1", "order_by=email"} {
				e.do(e.MemberA, http.MethodGet, orgPath("shared.organization")+"?"+q, nil, http.StatusBadRequest)
			}

			// 團隊的父物件上的角色。
			m = e.do(e.MemberA, http.MethodGet, prefix+"role_user_access/shared.view_team/"+id(ta.ID)+"/?username=adminA", nil, http.StatusOK)
			if got := roles(results(m, "username")["adminA"]["object_role_assignments"]); !reflect.DeepEqual(got, []string{"indirect Organization Admin"}) {
				t.Errorf("team access = %v", got)
			}

			// 團隊的列表。
			rec = e.Do(&e.MemberA, http.MethodGet, prefix+"role_team_access/shared.organization/"+id(e.OrgA.ID)+"/", nil)
			teams := results(want(t, rec, http.StatusOK), "name")
			if len(teams) != 1 || !reflect.DeepEqual(roles(teams["TB"]["object_role_assignments"]), []string{"direct Viewer"}) ||
				teams["TB"]["organization"] != float64(e.OrgB.ID) {
				t.Errorf("teams = %v", teams)
			}
			if k := firstKeys(t, rec.Body.String()); k != "id,url,related,name,organization,object_role_assignments" {
				t.Errorf("keys = %s", k)
			}
			m = e.do(e.MemberA, http.MethodGet, teams["TB"]["related"].(obj)["details"].(string), nil, http.StatusOK)
			if r := m["results"].([]any); len(r) != 1 || r[0].(obj)["team"] != float64(tb.ID) || r[0].(obj)["intermediary_roles"] != nil {
				t.Errorf("team details = %v", m)
			}

			// 個別使用者的指派：只有授予這個物件權限的指派，團隊的指派列出團隊的角色。
			e.Assign(rbac.OrganizationMember, inTB, &e.OrgB.ID)
			rec = e.Do(&e.MemberA, http.MethodGet, details, nil)
			r := want(t, rec, http.StatusOK)["results"].([]any)
			if len(r) != 1 || r[0].(obj)["object_id"] != id(tb.ID) || !reflect.DeepEqual(roles(r[0].(obj)["intermediary_roles"]), []string{"direct Viewer"}) {
				t.Errorf("details = %v", r)
			}
			if k := firstKeys(t, rec.Body.String()); !strings.HasSuffix(k, "user,user_ansible_id,intermediary_roles") {
				t.Errorf("keys = %s", k)
			}
			m = e.do(e.MemberA, http.MethodGet, orgPath("shared.organization")+id(e.AdminA.ID)+"/", nil, http.StatusOK)
			if r := m["results"].([]any); len(r) != 1 || len(r[0].(obj)["intermediary_roles"].([]any)) != 0 {
				t.Errorf("adminA = %v", m)
			}
			m = e.do(e.MemberA, http.MethodGet, orgPath("shared.change_organization")+id(e.MemberA.ID)+"/", nil, http.StatusOK)
			if m["count"] != 0.0 {
				t.Errorf("memberA change = %v", m)
			}
			for _, q := range []string{
				"user_ansible_id=x", "user__email__startswith=a", "or__user__last_login__isnull=true", "created_by__email=a",
				"role_definition__created_by__email=a", "order_by=user__email",
			} {
				e.do(e.MemberA, http.MethodGet, details+"?"+q, nil, http.StatusBadRequest)
			}
			q := "?order_by=-created&content_type=shared.team&role_definition=" + id(e.role(rbac.TeamMember)) + "&user=" + id(inTB.ID)
			if m := e.do(e.MemberA, http.MethodGet, details+q, nil, http.StatusOK); m["count"] != 1.0 {
				t.Errorf("filtered details = %v", m)
			}
		})
	}
}

// firstKeys 回傳列表第一個物件的欄位名稱。
func firstKeys(t *testing.T, raw string) string {
	t.Helper()
	_, item, _ := strings.Cut(raw, `"results":[`)
	return strings.Join(apitest.Keys(t, []byte(item)), ",")
}

func TestAccessNotFound(t *testing.T) {
	e := newEnv(t)
	a, b := id(e.OrgA.ID), id(e.OrgB.ID)
	for _, p := range []string{
		"shared.organization/" + b + "/", // 看不到
		"shared.organization/999/", "shared.organization/0/", "shared.organization/-1/", "shared.organization/x/",
		"shared.organization/9b1f9a53-5f2b-4c0e-8a52-6d8f8a1f3c11/",
		"shared.host/" + a + "/", "organization/" + a + "/", "shared.add_team/" + a + "/", "shared.team/" + a + "/",
		"shared.organization/" + a + "/999/", "shared.organization/" + a + "/x/",
		"shared.organization/" + a + "/" + id(e.Outsider.ID) + "/", // 看不到，也沒有權限
	} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			e.do(e.MemberA, method, v2+"role_user_access/"+p, nil, http.StatusNotFound)
			e.do(e.MemberA, method, gateway+"role_team_access/"+p, nil, http.StatusNotFound)
		}
	}
	p := v2 + "role_user_access/shared.organization/" + a + "/"
	want(t, e.Do(nil, http.MethodGet, p, nil), http.StatusUnauthorized)
	e.do(e.Super, http.MethodPost, p, obj{}, http.StatusMethodNotAllowed)
	// 看得到但沒有權限的使用者：空的列表。
	if m := e.do(e.Super, http.MethodGet, p+id(e.Outsider.ID)+"/", nil, http.StatusOK); m["count"] != 0.0 {
		t.Errorf("outsider = %v", m)
	}
	m := e.do(e.Super, http.MethodOptions, p, nil, http.StatusOK)
	if g, _ := m["actions"].(obj)["GET"].(obj); g["object_role_assignments"] == nil {
		t.Errorf("OPTIONS = %v", m)
	}
}

// TestAccessRoleNameFilter：以角色名稱篩選存取列表時，只比對授予這個物件權限的指派，使用者與團隊在其他
// 物件上的角色不會符合（ADR 0039）。
func TestAccessRoleNameFilter(t *testing.T) {
	for _, prefix := range []string{v2, gateway} {
		t.Run(prefix, func(t *testing.T) {
			e := newEnv(t)
			// both 是 A 的成員、C 的管理者（C 沒有團隊，不會經由團隊取得 A 的權限）；TB 在 A 上是 Viewer、在 B
			// 上是 Other。
			both, orgC := e.User("both", false), e.Org("C")
			e.Assign(rbac.OrganizationMember, both, &e.OrgA.ID)
			e.Assign(rbac.OrganizationAdmin, both, &orgC.ID)
			tb := e.Team("TB", e.OrgB)
			for _, a := range []struct {
				name string
				org  int64
			}{{"Viewer", e.OrgA.ID}, {"Other", e.OrgB.ID}} {
				if _, err := e.RBAC.AssignTeam(t.Context(), nil, e.custom(a.name, rbac.ViewOrganization), tb.ID, &a.org); err != nil {
					t.Fatal(err)
				}
			}
			users := prefix + "role_user_access/shared.organization/" + id(e.OrgA.ID) + "/?"
			teams := prefix + "role_team_access/shared.organization/" + id(e.OrgA.ID) + "/?"
			names := func(path, key string) []string {
				t.Helper()
				m := e.do(e.MemberA, http.MethodGet, path+"&order_by="+key, nil, http.StatusOK)
				out := []string{}
				for _, r := range m["results"].([]any) {
					out = append(out, r.(obj)[key].(string))
				}
				return out
			}
			for _, c := range []struct {
				path, key string
				want      []string
			}{
				{users + "role_assignments__role_definition__name__icontains=admin", "username", []string{"adminA"}},
				{users + "role_assignments__role_definition__name=Organization+Member", "username", []string{"both", "memberA"}},
				{users + "role_assignments__role_definition__name__icontains=member&username=both", "username", []string{"both"}},
				{users + "not__role_assignments__role_definition__name__icontains=admin&is_superuser=false", "username", []string{"auditor", "both", "memberA"}},
				{users + "role_assignments__role_definition=" + id(e.role(rbac.OrganizationAdmin)), "username", []string{"adminA"}},
				{teams + "role_assignments__role_definition__name=Viewer", "name", []string{"TB"}},
				{teams + "role_assignments__role_definition__name=Other", "name", []string{}},
			} {
				if got := names(c.path, c.key); !reflect.DeepEqual(got, c.want) {
					t.Errorf("%s = %v, want %v", c.path, got, c.want)
				}
			}
			// 指派的其他欄位與角色的其他欄位不能篩選。
			for _, q := range []string{
				"role_assignments__user__email=a", "role_assignments__content_type=shared.team", "role_assignments__object_id=1",
				"role_assignments__role_definition__description=a", "role_assignments__role_definition__created_by__email=a",
				"order_by=role_assignments__role_definition__name",
			} {
				e.do(e.MemberA, http.MethodGet, users+q, nil, http.StatusBadRequest)
			}
			e.do(e.MemberA, http.MethodGet, teams+"role_assignments__team__name=x", nil, http.StatusBadRequest)
		})
	}
}

// TestAccessRoleFilterMatchesOutput：在各種存取列表上，以每個角色名稱篩選的結果，等於輸出中
// object_role_assignments 有這個角色的對象（直接、全域、父物件、經由團隊的指派，ADR 0039）。團隊不能
// 有團隊的權限，所以沒有團隊對團隊的存取列表。
func TestAccessRoleFilterMatchesOutput(t *testing.T) {
	e := newEnv(t)
	adminB, inTB := e.User("adminB", false), e.User("inTB", false)
	tb, ta := e.Team("TB", e.OrgB), e.Team("TA", e.OrgA)
	if _, err := e.RBAC.AssignTeam(t.Context(), nil, e.custom("Viewer", rbac.ViewOrganization), tb.ID, &e.OrgA.ID); err != nil {
		t.Fatal(err)
	}
	e.Assign(rbac.OrganizationAdmin, adminB, &e.OrgB.ID)
	e.Assign(rbac.TeamMember, inTB, &tb.ID)
	e.Assign(rbac.TeamAdmin, inTB, &ta.ID)
	e.Assign(rbac.TeamMember, e.MemberA, &ta.ID)
	org, team := id(e.OrgA.ID), id(ta.ID)
	for _, c := range []struct{ path, key string }{
		{"role_user_access/shared.organization/" + org + "/", "username"},
		{"role_user_access/shared.view_organization/" + org + "/", "username"},
		{"role_user_access/shared.change_organization/" + org + "/", "username"},
		{"role_user_access/shared.team/" + team + "/", "username"},
		{"role_user_access/shared.change_team/" + team + "/", "username"},
		{"role_team_access/shared.organization/" + org + "/", "name"},
	} {
		for _, prefix := range []string{v2, gateway} {
			path := prefix + c.path + "?page_size=200"
			byRole := map[string][]string{}
			for _, r := range e.do(e.AdminA, http.MethodGet, path, nil, http.StatusOK)["results"].([]any) {
				for _, a := range r.(obj)["object_role_assignments"].([]any) {
					name := a.(obj)["role_definition"].(obj)["name"].(string)
					if who := r.(obj)[c.key].(string); !slices.Contains(byRole[name], who) {
						byRole[name] = append(byRole[name], who)
					}
				}
			}
			if len(byRole) == 0 {
				t.Errorf("%s: no roles", path)
			}
			for name, want := range byRole {
				var got []string
				m := e.do(e.AdminA, http.MethodGet, path+"&role_assignments__role_definition__name="+url.QueryEscape(name), nil, http.StatusOK)
				for _, r := range m["results"].([]any) {
					got = append(got, r.(obj)[c.key].(string))
				}
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("%s role %q = %v, want %v", path, name, got, want)
				}
			}
		}
	}
}
