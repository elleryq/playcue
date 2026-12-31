package rbacapi_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

const (
	v2      = "/api/v2/"
	gateway = "/api/gateway/v1/"
	denied  = "You do not have permission to perform this action."
)

var (
	want = apitest.Want
	id   = apitest.ID
)

type obj = map[string]any

// env 加上角色與常用的請求。
type env struct {
	*apitest.Env
	t *testing.T
}

func newEnv(t *testing.T) *env { return &env{apitest.New(t), t} }

func (e *env) role(name string) int64 {
	e.t.Helper()
	rd, err := e.RBAC.GetRoleDefinitionByName(e.t.Context(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return rd.ID
}

// custom 建立組織的自訂角色。
func (e *env) custom(name string, perms ...string) int64 {
	e.t.Helper()
	org := rbac.TypeOrganization
	rd, err := e.RBAC.CreateRoleDefinition(e.t.Context(), nil, rbac.RoleDefinition{Name: name, ContentType: &org, Permissions: perms})
	if err != nil {
		e.t.Fatal(err)
	}
	return rd.ID
}

func (e *env) do(u identity.User, method, path string, body any, status int) obj {
	e.t.Helper()
	return want(e.t, e.Do(&u, method, path, body), status)
}

// body 確認狀態碼與完整的內容（JSON）。
func body(t *testing.T, rec *httptest.ResponseRecorder, status int, wantBody string) {
	t.Helper()
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != status || got != wantBody {
		t.Errorf("response = %d %s, want %d %s", rec.Code, got, status, wantBody)
	}
}

func pk(m obj) int64 { return int64(m["id"].(float64)) }

func TestRoleDefinitionCRUD(t *testing.T) {
	for _, prefix := range []string{v2, gateway} {
		t.Run(prefix, func(t *testing.T) {
			e := newEnv(t)
			path := prefix + "role_definitions/"
			rec := e.Do(&e.Super, http.MethodPost, path, obj{
				"name": "Viewer", "content_type": "shared.organization",
				"permissions": []string{"shared.view_organization", "shared.change_organization"},
			})
			m := want(t, rec, http.StatusCreated)
			self := path + id(pk(m)) + "/"
			if rec.Header().Get("Location") != self || m["url"] != self {
				t.Errorf("url = %v, Location = %s", m["url"], rec.Header().Get("Location"))
			}
			if got := apitest.Keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
				"id", "url", "related", "summary_fields", "permissions", "content_type", "modified", "created",
				"name", "description", "managed", "modified_by", "created_by",
			}) {
				t.Errorf("keys = %v", got)
			}
			if m["content_type"] != "shared.organization" || m["managed"] != false || m["created_by"] != float64(e.Super.ID) ||
				!reflect.DeepEqual(m["permissions"], []any{"shared.change_organization", "shared.view_organization"}) {
				t.Errorf("created = %v", m)
			}
			by := prefix + "users/" + id(e.Super.ID) + "/"
			if !reflect.DeepEqual(m["related"], obj{
				"created_by": by, "modified_by": by,
				"user_assignments": self + "user_assignments/", "team_assignments": self + "team_assignments/",
			}) {
				t.Errorf("related = %v", m["related"])
			}

			// 修改：沒有出現的欄位不變；相同的 content_type 可以送出。
			m = e.do(e.Super, http.MethodPatch, self, obj{"description": "d", "content_type": "shared.organization"}, http.StatusOK)
			if m["name"] != "Viewer" || m["description"] != "d" || len(m["permissions"].([]any)) != 2 {
				t.Errorf("patched = %v", m)
			}
			m = e.do(e.Super, http.MethodPut, self, obj{"name": "V2", "permissions": []string{"shared.view_organization"}}, http.StatusOK)
			if m["name"] != "V2" || m["description"] != "d" || len(m["permissions"].([]any)) != 1 {
				t.Errorf("put = %v", m)
			}
			for _, ct := range []any{"shared.team", nil, ""} {
				body(t, e.Do(&e.Super, http.MethodPatch, self, obj{"content_type": ct}), http.StatusBadRequest,
					`{"content_type":["The content type of a role definition can not be changed."]}`)
			}

			// 所有登入的使用者都能讀取，只有 superuser 能寫入。
			for _, u := range []identity.User{e.Outsider, e.AdminA, e.Auditor} {
				if m := e.do(u, http.MethodGet, self, nil, http.StatusOK); m["name"] != "V2" {
					t.Errorf("%s sees %v", u.Username, m)
				}
				for method, p := range map[string]string{http.MethodPost: path, http.MethodPatch: self, http.MethodPut: self, http.MethodDelete: self} {
					if m := e.do(u, method, p, obj{}, http.StatusForbidden); m["detail"] != denied {
						t.Errorf("%s %s = %v", method, p, m)
					}
				}
				if a, _ := e.do(u, http.MethodOptions, path, nil, http.StatusOK)["actions"].(obj); a["POST"] != nil {
					t.Errorf("OPTIONS lists POST for %s", u.Username)
				}
			}
			a := e.do(e.Super, http.MethodOptions, path, nil, http.StatusOK)["actions"].(obj)
			if a["POST"] == nil {
				t.Error("OPTIONS without POST for superuser")
			}
			want(t, e.Do(nil, http.MethodGet, path, nil), http.StatusUnauthorized)

			e.do(e.Super, http.MethodDelete, self, nil, http.StatusNoContent)
			e.do(e.Super, http.MethodGet, self, nil, http.StatusNotFound)
		})
	}
}

func TestRoleDefinitionErrors(t *testing.T) {
	e := newEnv(t)
	path := v2 + "role_definitions/"
	valid := func(changes obj) obj {
		b := obj{"name": "x", "content_type": "shared.organization", "permissions": []string{"shared.view_organization"}}
		maps.Copy(b, changes)
		return b
	}
	for _, c := range []struct {
		body obj
		want string
	}{
		{obj{}, `{"name":["This field is required."],"permissions":["This field is required."]}`},
		{valid(obj{"permissions": nil}), `{"permissions":["This field may not be null."]}`},
		{valid(obj{"permissions": "shared.view_organization"}), `{"permissions":["Expected a list of items but got type \"str\"."]}`},
		{valid(obj{"permissions": 1}), `{"permissions":["Expected a list of items but got type \"int\"."]}`},
		{valid(obj{"permissions": json.RawMessage("1.0")}), `{"permissions":["Expected a list of items but got type \"float\"."]}`},
		{valid(obj{"permissions": []any{1}}), `{"permissions":["Each content type must be a valid slug string"]}`},
		{
			valid(obj{"permissions": []string{"view_organization"}}),
			`{"permissions":["Cannot use permission with api_slug 'view_organization', object does not exist"]}`,
		},
		{valid(obj{"content_type": "organization"}), `{"content_type":["Cannot use type with api_slug 'organization', object does not exist"]}`},
		{valid(obj{"content_type": nil}), `{"content_type":["System-wide roles are not enabled"]}`},
		{valid(obj{"content_type": "shared.team"}), `{"__all__":["Creating custom roles for teams is disabled"]}`},
		{valid(obj{"name": "Organization Admin"}), `{"name":["Role definition with this name already exists."]}`},
		{valid(obj{"permissions": []string{"shared.change_organization"}}), `{"permissions":["Permissions for model organization needs to include view, got: change_organization"]}`},
		// 欄位的驗證失敗（包含名稱重複）時不執行跨欄位的驗證，跨欄位的錯誤不和欄位錯誤一起回傳
		// （同 DRF，#39）。名稱空白由 roleDefinitionInput 擋下（修改前就是這樣，留作回歸測試）。
		{valid(obj{"name": "", "content_type": nil}), `{"name":["This field may not be blank."]}`},
		{valid(obj{"name": "", "content_type": "shared.team"}), `{"name":["This field may not be blank."]}`},
		{valid(obj{"name": "", "permissions": []string{"shared.change_organization"}}), `{"name":["This field may not be blank."]}`},
		{valid(obj{"name": "Organization Admin", "content_type": nil}), `{"name":["Role definition with this name already exists."]}`},
		{valid(obj{"name": "Organization Admin", "content_type": "shared.team"}), `{"name":["Role definition with this name already exists."]}`},
		{
			valid(obj{"name": "Organization Admin", "permissions": []string{"shared.change_organization"}}),
			`{"name":["Role definition with this name already exists."]}`,
		},
		// 其他欄位的錯誤與名稱重複一起回傳（#86）；以去掉前後空白的名稱查詢，名稱本身不合法時不查詢。
		{
			valid(obj{"name": " Organization Admin ", "permissions": []string{"bogus"}}),
			`{"name":["Role definition with this name already exists."],"permissions":["Cannot use permission with api_slug 'bogus', object does not exist"]}`,
		},
		{
			valid(obj{"name": "", "permissions": []string{"bogus"}}),
			`{"name":["This field may not be blank."],"permissions":["Cannot use permission with api_slug 'bogus', object does not exist"]}`,
		},
		{
			valid(obj{"name": "Organization Admin", "permissions": []string{"bogus"}}),
			`{"name":["Role definition with this name already exists."],"permissions":["Cannot use permission with api_slug 'bogus', object does not exist"]}`,
		},
		{
			valid(obj{"name": "Organization Admin", "content_type": "bogus", "description": nil}),
			`{"content_type":["Cannot use type with api_slug 'bogus', object does not exist"],"description":["This field may not be null."],"name":["Role definition with this name already exists."]}`,
		},
	} {
		body(t, e.Do(&e.Super, http.MethodPost, path, c.body), http.StatusBadRequest, c.want)
	}

	// 修改時也相同：名稱重複不和跨欄位的錯誤一起回傳，與欄位錯誤（包含不能修改的 content_type）一起回傳。
	viewer := path + id(e.custom("Viewer", "view_organization")) + "/"
	body(t, e.Do(&e.Super, http.MethodPatch, viewer, obj{"name": "Organization Admin", "permissions": []string{"shared.change_organization"}}),
		http.StatusBadRequest, `{"name":["Role definition with this name already exists."]}`)
	body(t, e.Do(&e.Super, http.MethodPatch, viewer, obj{"name": "Organization Admin", "permissions": []string{"bogus"}}),
		http.StatusBadRequest, `{"name":["Role definition with this name already exists."],"permissions":["Cannot use permission with api_slug 'bogus', object does not exist"]}`)
	body(t, e.Do(&e.Super, http.MethodPatch, viewer, obj{"name": "Organization Admin", "content_type": "shared.team"}),
		http.StatusBadRequest, `{"content_type":["The content type of a role definition can not be changed."],"name":["Role definition with this name already exists."]}`)
	// 名稱沒有出現在 PATCH 中時不檢查；維持自己的名稱不算重複。
	body(t, e.Do(&e.Super, http.MethodPatch, viewer, obj{"permissions": []string{"bogus"}}),
		http.StatusBadRequest, `{"permissions":["Cannot use permission with api_slug 'bogus', object does not exist"]}`)
	body(t, e.Do(&e.Super, http.MethodPatch, viewer, obj{"name": "Viewer", "permissions": []string{"bogus"}}),
		http.StatusBadRequest, `{"permissions":["Cannot use permission with api_slug 'bogus', object does not exist"]}`)
	e.do(e.Super, http.MethodPatch, viewer, obj{"name": "Viewer", "description": "x"}, http.StatusOK)

	// 內建角色不能修改或刪除。
	self := path + id(e.role(rbac.OrganizationAdmin)) + "/"
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		body(t, e.Do(&e.Super, method, self, obj{"description": "x"}), http.StatusBadRequest, `["Role is managed by the system"]`)
	}
}

func TestRoleDefinitionFilter(t *testing.T) {
	e := newEnv(t)
	for q, n := range map[string]int{
		"content_type__model=organization":          6,
		"content_type__api_slug=shared.team":        2,
		"content_type=shared.team":                  2,
		"content_type__model__in=organization,team": 8,
		"content_type__isnull=true":                 1,
		"managed=true":                              20,
		"content_type__model=executionenvironment":  1,
		"or__name=Team+Admin&or__id=0":              1, // awx.awx 的 name_or_id
		"content_type__model=project":               3,
		"content_type__model=host":                  0,
	} {
		m := e.do(e.Outsider, http.MethodGet, v2+"role_definitions/?"+q, nil, http.StatusOK)
		if int(m["count"].(float64)) != n {
			t.Errorf("%s: count = %v, want %d", q, m["count"], n)
		}
	}
	m := e.do(e.Super, http.MethodGet, v2+"role_definitions/?content_type__isnull=true", nil, http.StatusOK)
	if r := m["results"].([]any)[0].(obj); r["content_type"] != nil || r["name"] != rbac.PlatformAuditor {
		t.Errorf("global role = %v", r)
	}
}

func TestAssignments(t *testing.T) {
	for _, prefix := range []string{v2, gateway} {
		t.Run(prefix, func(t *testing.T) {
			e := newEnv(t)
			tm := e.Team("T", e.OrgA)
			member := e.role(rbac.OrganizationMember)
			path := prefix + "role_user_assignments/"
			req := obj{"user": e.Outsider.ID, "role_definition": member, "object_id": e.OrgA.ID}

			rec := e.Do(&e.AdminA, http.MethodPost, path, req)
			m := want(t, rec, http.StatusCreated)
			self := path + id(pk(m)) + "/"
			if got := apitest.Keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
				"id", "url", "related", "summary_fields", "created", "created_by", "content_type", "object_id",
				"object_ansible_id", "role_definition", "user", "user_ansible_id",
			}) {
				t.Errorf("keys = %v", got)
			}
			if rec.Header().Get("Location") != self || m["url"] != self || m["object_id"] != id(e.OrgA.ID) ||
				m["content_type"] != "shared.organization" || m["user"] != float64(e.Outsider.ID) ||
				m["role_definition"] != float64(member) || m["created_by"] != float64(e.AdminA.ID) || m["user_ansible_id"] != nil {
				t.Errorf("created = %v", m)
			}
			if !reflect.DeepEqual(m["related"], obj{
				"created_by": prefix + "users/" + id(e.AdminA.ID) + "/", "user": prefix + "users/" + id(e.Outsider.ID) + "/",
				"role_definition": prefix + "role_definitions/" + id(member) + "/",
				"content_object":  prefix + "organizations/" + id(e.OrgA.ID) + "/",
			}) {
				t.Errorf("related = %v", m["related"])
			}
			org := obj{"id": float64(e.OrgA.ID), "name": "A"}
			if prefix == v2 {
				org["description"] = ""
			}
			sum := m["summary_fields"].(obj)
			if !reflect.DeepEqual(sum["content_object"], org) || sum["role_definition"].(obj)["name"] != rbac.OrganizationMember ||
				sum["user"].(obj)["username"] != "outsider" || sum["created_by"].(obj)["username"] != "adminA" {
				t.Errorf("summary_fields = %v", sum)
			}

			// 重複指派回傳既有的指派；object_id 也可以是字串。
			req["object_id"] = id(e.OrgA.ID)
			if again := e.do(e.AdminA, http.MethodPost, path, req, http.StatusCreated); pk(again) != pk(m) {
				t.Errorf("again = %v", again)
			}
			// collection 以這些條件找出既有的指派。
			q := url.Values{"user": {id(e.Outsider.ID)}, "role_definition": {id(member)}, "object_id": {id(e.OrgA.ID)}}
			if l := e.do(e.AdminA, http.MethodGet, path+"?"+q.Encode(), nil, http.StatusOK); l["count"] != 1.0 {
				t.Errorf("find = %v", l)
			}
			for _, method := range []string{http.MethodPut, http.MethodPatch} {
				e.do(e.Super, method, self, obj{}, http.StatusMethodNotAllowed)
			}
			e.do(e.AdminA, http.MethodDelete, self, nil, http.StatusNoContent)
			e.do(e.AdminA, http.MethodGet, self, nil, http.StatusNotFound)

			// 團隊的指派。
			viewer := e.custom("Org Viewer", rbac.ViewOrganization)
			teams := prefix + "role_team_assignments/"
			m = e.do(e.AdminA, http.MethodPost, teams, obj{"team": tm.ID, "role_definition": viewer, "object_id": e.OrgA.ID}, http.StatusCreated)
			if m["team"] != float64(tm.ID) || m["summary_fields"].(obj)["team"].(obj)["name"] != "T" || m["related"].(obj)["team"] != prefix+"teams/"+id(tm.ID)+"/" {
				t.Errorf("team assignment = %v", m)
			}
			l := e.do(e.AdminA, http.MethodGet, prefix+"role_definitions/"+id(viewer)+"/team_assignments/", nil, http.StatusOK)
			if l["count"] != 1.0 {
				t.Errorf("team_assignments = %v", l)
			}
			l = e.do(e.AdminA, http.MethodGet, prefix+"role_definitions/"+id(viewer)+"/user_assignments/", nil, http.StatusOK)
			if l["count"] != 0.0 {
				t.Errorf("user_assignments = %v", l)
			}
			e.do(e.AdminA, http.MethodDelete, teams+id(pk(m))+"/", nil, http.StatusNoContent)
			e.do(e.AdminA, http.MethodGet, teams+id(pk(m))+"/", nil, http.StatusNotFound)
		})
	}
}

// 指派的規則與成員子端點相同（ADR 0029）。
func TestAssignmentPermissions(t *testing.T) {
	e := newEnv(t)
	tm := e.Team("T", e.OrgA)
	memberB := e.User("memberB", false)
	e.Assign(rbac.OrganizationMember, memberB, &e.OrgB.ID)
	changer := e.User("changer", false)
	e.custom("Changer", rbac.ViewOrganization, rbac.ChangeOrganization)
	e.Assign("Changer", changer, &e.OrgA.ID)
	users, teams := v2+"role_user_assignments/", v2+"role_team_assignments/"
	admin, member, auditor := e.role(rbac.OrganizationAdmin), e.role(rbac.OrganizationMember), e.role(rbac.PlatformAuditor)
	viewer := e.custom("Viewer", rbac.ViewOrganization)

	for _, c := range []struct {
		name   string
		u      identity.User
		path   string
		body   obj
		status int
	}{
		{"member assigns", e.MemberA, users, obj{"user": e.MemberA.ID, "role_definition": admin, "object_id": e.OrgA.ID}, 403},
		{"change_organization is not enough for admin", changer, users, obj{"user": changer.ID, "role_definition": admin, "object_id": e.OrgA.ID}, 403},
		{"role within own permissions", changer, users, obj{"user": e.MemberA.ID, "role_definition": viewer, "object_id": e.OrgA.ID}, 201},
		{"member of another organization", e.AdminA, users, obj{"user": memberB.ID, "role_definition": member, "object_id": e.OrgA.ID}, 403},
		{"global role by organization admin", e.AdminA, users, obj{"user": e.AdminA.ID, "role_definition": auditor}, 403},
		{"global role by auditor", e.Auditor, users, obj{"user": e.Outsider.ID, "role_definition": auditor}, 403},
		{"global role by superuser", e.Super, users, obj{"user": e.Outsider.ID, "role_definition": auditor}, 201},
		{"team by member", e.MemberA, teams, obj{"team": tm.ID, "role_definition": viewer, "object_id": e.OrgA.ID}, 403},
	} {
		t.Run(c.name, func(t *testing.T) { want(t, e.Do(&c.u, http.MethodPost, c.path, c.body), c.status) })
	}

	// 撤銷：看不到的指派 404，看得到但沒有權限 403。
	find := func(user int64) string {
		t.Helper()
		m := e.do(e.Super, http.MethodGet, users+"?user="+id(user), nil, http.StatusOK)
		return users + id(pk(m["results"].([]any)[0].(obj))) + "/"
	}
	e.do(e.AdminA, http.MethodDelete, find(memberB.ID), nil, http.StatusNotFound)
	e.do(e.MemberA, http.MethodDelete, find(e.AdminA.ID), nil, http.StatusForbidden)
	e.do(changer, http.MethodDelete, find(e.AdminA.ID), nil, http.StatusForbidden)
	e.do(e.Auditor, http.MethodDelete, find(e.Auditor.ID), nil, http.StatusForbidden)
	e.do(e.Super, http.MethodDelete, find(e.Auditor.ID), nil, http.StatusNoContent)
	if m := e.do(e.Super, http.MethodGet, v2+"users/"+id(e.Auditor.ID)+"/", nil, http.StatusOK); m["is_system_auditor"] != false {
		t.Error("auditor remains")
	}

	e.Setting("MANAGE_ORGANIZATION_AUTH", false)
	e.do(e.AdminA, http.MethodPost, users, obj{"user": e.MemberA.ID, "role_definition": member, "object_id": e.OrgA.ID}, http.StatusForbidden)
}

func TestAssignmentErrors(t *testing.T) {
	e := newEnv(t)
	e.Setting("ORG_ADMINS_CAN_SEE_ALL_USERS", false)
	tm := e.Team("T", e.OrgA)
	tb := e.Team("TB", e.OrgB)
	users, teams := v2+"role_user_assignments/", v2+"role_team_assignments/"
	admin, member, auditor := e.role(rbac.OrganizationAdmin), e.role(rbac.OrganizationMember), e.role(rbac.PlatformAuditor)
	teamMember := e.role(rbac.TeamMember)
	noPK := func(field string, n int64) string {
		return `{"` + field + `":["Invalid pk \"` + id(n) + `\" - object does not exist."]}`
	}
	exactlyOne := `{"user":["Provide exactly one of user or user_ansible_id"],"user_ansible_id":["Provide exactly one of user or user_ansible_id"]}`
	ansibleID := "Django-ansible-base resource registry must be installed to use ansible_id fields"
	a, b := e.OrgA.ID, e.OrgB.ID
	for _, c := range []struct {
		name string
		u    identity.User
		path string
		body obj
		want string
	}{
		{"empty", e.Super, users, obj{}, `{"role_definition":["This field is required."]}`},
		{"no user", e.Super, users, obj{"role_definition": member, "object_id": a}, exactlyOne},
		{"null user", e.Super, users, obj{"role_definition": member, "object_id": a, "user": nil, "user_ansible_id": nil}, exactlyOne},
		{"ansible_id", e.Super, users, obj{"role_definition": member, "object_id": a, "user_ansible_id": "x"}, `{"user_ansible_id":["` + ansibleID + `"]}`},
		{"unknown role", e.Super, users, obj{"user": e.MemberA.ID, "role_definition": 999, "object_id": a}, noPK("role_definition", 999)},
		{"unknown user", e.Super, users, obj{"user": 999, "role_definition": member, "object_id": a}, noPK("user", 999)},
		{"hidden user", e.AdminA, users, obj{"user": e.Outsider.ID, "role_definition": member, "object_id": a}, noPK("user", e.Outsider.ID)},
		{"unknown object", e.Super, users, obj{"user": e.MemberA.ID, "role_definition": member, "object_id": 999}, noPK("object_id", 999)},
		{"hidden object", e.AdminA, users, obj{"user": e.MemberA.ID, "role_definition": member, "object_id": b}, noPK("object_id", b)},
		{"object name", e.Super, users, obj{"user": e.MemberA.ID, "role_definition": member, "object_id": "A"}, `{"object_id":["Incorrect type. Expected pk value, received str."]}`},
		{"no object", e.Super, users, obj{"user": e.MemberA.ID, "role_definition": member}, `{"object_id":["Object must be specified for this role assignment"]}`},
		{"global with object", e.Super, users, obj{"user": e.MemberA.ID, "role_definition": auditor, "object_id": a}, `{"object_id":["System role does not allow for object assignment"]}`},
		{"hidden team", e.AdminA, teams, obj{"team": tb.ID, "role_definition": member, "object_id": a}, noPK("team", tb.ID)},
		{"team as organization admin", e.Super, teams, obj{"team": tm.ID, "role_definition": admin, "object_id": a}, `["Assigning organization member permission to teams is not allowed"]`},
		{"team of team", e.Super, teams, obj{"team": tm.ID, "role_definition": teamMember, "object_id": tm.ID}, `["Assigning team permissions to other teams is not allowed"]`},
		{"global team", e.Super, teams, obj{"team": tm.ID, "role_definition": auditor}, `["Global roles are not enabled for teams"]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			body(t, e.Do(&c.u, http.MethodPost, c.path, c.body), http.StatusBadRequest, c.want)
		})
	}
}

// 同時修改角色的不同欄位：後取得鎖的請求以最新的內容套用，不會蓋掉前一個。
func TestRoleDefinitionPatchUsesLatest(t *testing.T) {
	e := newEnv(t)
	rd := e.custom("R", rbac.ViewOrganization)
	ctx := t.Context()
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "UPDATE role_definitions SET description = 'new' WHERE id = $1", rd); err != nil {
		t.Fatal(err)
	}
	done := e.Async(&e.Super, http.MethodPatch, v2+"role_definitions/"+id(rd)+"/", obj{"name": "R2"})
	e.WaitForLockWaiters(1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if m := want(t, e.Await(done), http.StatusOK); m["name"] != "R2" || m["description"] != "new" {
		t.Errorf("patched = %v", m)
	}
}

// 等鎖期間失去 superuser 的 actor 不能寫入角色。
func TestRoleDefinitionRecheckedUnderLock(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "UPDATE users SET is_superuser = false WHERE id = $1", e.Super.ID); err != nil {
		t.Fatal(err)
	}
	done := e.Async(&e.Super, http.MethodPost, v2+"role_definitions/", obj{
		"name": "x", "content_type": "shared.organization", "permissions": []string{"shared.view_organization"},
	})
	e.WaitForLockWaiters(1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	want(t, e.Await(done), http.StatusForbidden)
}

// 修改角色與把同一個角色指派給修改者同時進行：兩邊都先鎖使用者再鎖角色，不會 deadlock（ADR 0030）。
func TestRoleDefinitionAndAssignmentDoNotDeadlock(t *testing.T) {
	e := newEnv(t)
	other := e.User("other", true)
	rd := e.custom("R", rbac.ViewOrganization)
	for i := range 30 {
		editor := []identity.User{e.Super, other}[i%2]
		patch := e.Async(&editor, http.MethodPatch, v2+"role_definitions/"+id(rd)+"/", obj{"name": "R" + id(int64(i))})
		org := e.Org("O" + id(int64(i)))
		assign := e.Async(&other, http.MethodPost, v2+"role_user_assignments/", obj{"user": e.Super.ID, "role_definition": rd, "object_id": org.ID})
		want(t, e.Await(patch), http.StatusOK)
		want(t, e.Await(assign), http.StatusCreated)
	}
}

func TestAssignmentVisibility(t *testing.T) {
	e := newEnv(t)
	e.Assign(rbac.OrganizationMember, e.Outsider, &e.OrgB.ID)
	for _, c := range []struct {
		u identity.User
		n float64
	}{{e.Super, 4}, {e.Auditor, 4}, {e.AdminA, 2}, {e.MemberA, 2}, {e.Outsider, 1}} {
		if m := e.do(c.u, http.MethodGet, v2+"role_user_assignments/", nil, http.StatusOK); m["count"] != c.n {
			b, _ := json.Marshal(m)
			t.Errorf("%s: %s, want %v", c.u.Username, b, c.n)
		}
	}
	// 子端點也套用可見範圍。
	p := v2 + "role_definitions/" + id(e.role(rbac.OrganizationMember)) + "/user_assignments/"
	if m := e.do(e.AdminA, http.MethodGet, p, nil, http.StatusOK); m["count"] != 1.0 {
		t.Errorf("user_assignments = %v", m)
	}
}

// collection 以 *_ansible_id 找既有的指派並取第一筆，忽略這些參數會找到別人的指派（ADR 0030）。
func TestAssignmentAnsibleIDFilter(t *testing.T) {
	e := newEnv(t)
	member := id(e.role(rbac.OrganizationMember))
	for _, prefix := range []string{v2, gateway} {
		for _, path := range []string{
			"role_user_assignments/", "role_team_assignments/",
			"role_definitions/" + member + "/user_assignments/", "role_definitions/" + member + "/team_assignments/",
		} {
			for _, name := range []string{"user_ansible_id", "team_ansible_id", "object_ansible_id", "assignment"} {
				body(t, e.Do(&e.Super, http.MethodGet, prefix+path+"?role_definition="+member+"&"+name+"=x", nil), http.StatusBadRequest,
					`{"detail":"`+name+`: Django-ansible-base resource registry must be installed to use ansible_id fields"}`)
				e.do(e.Super, http.MethodGet, prefix+path+"?"+name+"=", nil, http.StatusOK)
			}
		}
	}
	// 資源類型沒有穩定的 id，不能以它篩選。
	e.do(e.Super, http.MethodGet, v2+"role_user_assignments/?content_type__id=1", nil, http.StatusBadRequest)
}

// 管理團隊的人可以撤銷其他組織指派給團隊的角色，恢復對成員的管理；不能指派（ADR 0030）。
func TestTeamAssignmentRevokedByTeamManager(t *testing.T) {
	e := newEnv(t)
	adminB, b := e.User("adminB", false), e.User("b", false)
	e.Assign(rbac.OrganizationAdmin, adminB, &e.OrgB.ID)
	e.Assign(rbac.OrganizationMember, b, &e.OrgB.ID)
	tb := e.Team("TB", e.OrgB)
	e.Assign(rbac.TeamMember, b, &tb.ID)
	teams := v2 + "role_team_assignments/"
	req := obj{"team": tb.ID, "role_definition": e.custom("Viewer", rbac.ViewOrganization), "object_id": e.OrgA.ID}
	self := teams + id(pk(e.do(e.AdminA, http.MethodPost, teams, req, http.StatusCreated))) + "/"
	member := v2 + "users/" + id(b.ID) + "/"

	e.do(adminB, http.MethodPatch, member, obj{"first_name": "x"}, http.StatusForbidden)
	e.do(adminB, http.MethodPost, teams, req, http.StatusForbidden)
	e.do(b, http.MethodDelete, self, nil, http.StatusForbidden)
	e.do(e.Outsider, http.MethodDelete, self, nil, http.StatusNotFound)
	e.do(e.MemberA, http.MethodDelete, self, nil, http.StatusForbidden)
	e.do(adminB, http.MethodDelete, self, nil, http.StatusNoContent)
	e.do(adminB, http.MethodPatch, member, obj{"first_name": "x"}, http.StatusOK)
}

// 團隊的指派與撤銷在鎖住 actor 後重新檢查權限。
func TestTeamAssignmentRecheckedUnderLock(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	tm := e.Team("T", e.OrgA)
	teams := v2 + "role_team_assignments/"
	viewer, other := e.custom("Viewer", rbac.ViewOrganization), e.custom("Other", rbac.ViewOrganization)
	m := e.do(e.AdminA, http.MethodPost, teams, obj{"team": tm.ID, "role_definition": viewer, "object_id": e.OrgA.ID}, http.StatusCreated)

	release := e.LockUsers(e.AdminA.ID)
	// 同一個 actor 的兩個請求都在等待。
	assign := e.Async(&e.AdminA, http.MethodPost, teams, obj{"team": tm.ID, "role_definition": other, "object_id": e.OrgA.ID})
	revoke := e.Async(&e.AdminA, http.MethodDelete, teams+id(pk(m))+"/", nil)
	e.WaitForLockWaiters(2)
	if _, err := e.Pool.Exec(ctx, "DELETE FROM role_user_assignments WHERE user_id = $1", e.AdminA.ID); err != nil {
		t.Fatal(err)
	}
	release()
	want(t, e.Await(assign), http.StatusForbidden)
	want(t, e.Await(revoke), http.StatusForbidden)
}

// 等待鎖的期間，指派的角色、對象或物件被刪除時，與一開始就不存在的狀態碼相同。
func TestAssignmentDeletedWhileWaiting(t *testing.T) {
	for _, c := range []struct {
		name, path, del, field string
	}{
		{"user", "role_user_assignments/", "DELETE FROM users WHERE username = 'outsider'", "user"},
		{"user role", "role_user_assignments/", "DELETE FROM role_definitions WHERE name = 'Viewer'", "role_definition"},
		{"user object", "role_user_assignments/", "DELETE FROM organizations WHERE name = 'A'", "object_id"},
		{"team", "role_team_assignments/", "DELETE FROM teams WHERE name = 'T'", "team"},
		{"team role", "role_team_assignments/", "DELETE FROM role_definitions WHERE name = 'Viewer'", "role_definition"},
		{"team object", "role_team_assignments/", "DELETE FROM organizations WHERE name = 'A'", "object_id"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			tm := e.Team("T", e.OrgB)
			req := obj{"role_definition": e.custom("Viewer", rbac.ViewOrganization), "object_id": e.OrgA.ID}
			if strings.HasPrefix(c.path, "role_user") {
				req["user"] = e.Outsider.ID
			} else {
				req["team"] = tm.ID
			}
			commit := e.begin(c.del)
			done := e.Async(&e.Super, http.MethodPost, v2+c.path, req)
			e.WaitForLockWaiters(1)
			commit()
			if m := want(t, e.Await(done), http.StatusBadRequest); len(m) != 1 || m[c.field] == nil {
				t.Errorf("response = %v, want an error on %s", m, c.field)
			}
		})
	}

	// 撤銷時對象使用者已刪除：指派也不存在了。
	e := newEnv(t)
	e.Assign(rbac.OrganizationMember, e.Outsider, &e.OrgA.ID)
	m := e.do(e.Super, http.MethodGet, v2+"role_user_assignments/?user="+id(e.Outsider.ID), nil, http.StatusOK)
	self := v2 + "role_user_assignments/" + id(pk(m["results"].([]any)[0].(obj))) + "/"
	commit := e.begin("DELETE FROM users WHERE username = 'outsider'")
	done := e.Async(&e.Super, http.MethodDelete, self, nil)
	e.WaitForLockWaiters(1)
	commit()
	want(t, e.Await(done), http.StatusNotFound)
}

// begin 在另一個交易中執行 sql，回傳 commit 的函式。
func (e *env) begin(sql string) (commit func()) {
	e.t.Helper()
	ctx := e.t.Context()
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, sql); err != nil {
		e.t.Fatal(err)
	}
	return func() {
		if err := tx.Commit(ctx); err != nil {
			e.t.Fatal(err)
		}
	}
}

// 刪除角色與刪除使用者以不同的順序修改指派：使用者 u 有這個角色，也把它指派給別人。先鎖住角色，不會
// deadlock（ADR 0030）。trigger 延長刪除指派的時間，沒有鎖時一定會發生。
func TestDeleteRoleAndUserDoNotDeadlock(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	other := e.User("other", true)
	if _, err := e.Pool.Exec(ctx, `CREATE FUNCTION slow() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.2); RETURN OLD; END $$;
		CREATE TRIGGER a_slow BEFORE DELETE ON role_user_assignments FOR EACH ROW EXECUTE FUNCTION slow()`); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		n := id(int64(i))
		rd := e.custom("R"+n, rbac.ViewOrganization)
		u, v := e.User("u"+n, false), e.User("v"+n, false)
		// v 的指派先建立，刪除角色時先刪除它；刪除 u 時先刪除 u 自己的指派。
		if _, err := e.RBAC.AssignUser(ctx, &u.ID, rd, v.ID, &e.OrgA.ID); err != nil {
			t.Fatal(err)
		}
		e.Assign("R"+n, u, &e.OrgA.ID)
		delUser := func() <-chan *httptest.ResponseRecorder {
			return e.Async(&other, http.MethodDelete, v2+"users/"+id(u.ID)+"/", nil)
		}
		delRole := func() <-chan *httptest.ResponseRecorder {
			return e.Async(&e.Super, http.MethodDelete, v2+"role_definitions/"+id(rd)+"/", nil)
		}
		first, second := delUser, delRole
		if i == 1 {
			first, second = delRole, delUser
		}
		a := first()
		time.Sleep(50 * time.Millisecond)
		b := second()
		want(t, e.Await(a), http.StatusNoContent)
		want(t, e.Await(b), http.StatusNoContent)
	}
}
