package controller_test

import (
	"maps"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

const eesPath = v2 + "execution_environments/"

func (e *invEnv) ee(u identity.User, extra obj) (string, obj) {
	e.T.Helper()
	body := obj{"name": "ee", "image": "quay.io/x/ee:1", "organization": e.OrgA.ID}
	maps.Copy(body, extra)
	return e.post(u, "execution_environments/", body)
}

func (e *invEnv) registry(name string, org int64) int64 {
	e.T.Helper()
	typ := e.get(e.Super, "credential_types/?namespace=registry")["results"].([]any)[0].(obj)["id"]
	c, _ := e.post(e.Super, "credentials/", obj{
		"name": name, "credential_type": typ, "organization": org, "inputs": obj{"host": "quay.io", "username": "u", "password": "s3cret"},
	})
	return num(c)
}

func (e *invEnv) names(u identity.User, path string) []string {
	e.T.Helper()
	var out []string
	for _, r := range e.get(u, path)["results"].([]any) {
		out = append(out, r.(obj)["name"].(string))
	}
	slices.Sort(out)
	return out
}

func TestExecutionEnvironmentRepresentation(t *testing.T) {
	e := newInvEnv(t)
	c := e.registry("reg", e.OrgA.ID)
	rec := e.Do(&e.AdminA, http.MethodPost, eesPath, obj{
		"name": "ee", "image": "quay.io/x/ee:1", "organization": e.OrgA.ID, "credential": c, "pull": "always",
	})
	m := want(t, rec, http.StatusCreated)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
		"id", "type", "url", "related", "summary_fields", "created", "modified",
		"name", "description", "organization", "image", "managed", "credential", "pull",
	}) {
		t.Errorf("keys = %v", got)
	}
	if got := relatedKeys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
		"named_url", "created_by", "modified_by", "activity_stream", "organization", "credential",
	}) {
		t.Errorf("related = %v", got)
	}
	if m["type"] != "execution_environment" || m["managed"] != false || m["pull"] != "always" {
		t.Errorf("created = %v", m)
	}
	if s := m["summary_fields"].(obj)["credential"].(obj); s["kind"] != "registry" || s["name"] != "reg" {
		t.Errorf("credential summary = %v", s)
	}
	for name, u := range m["related"].(obj) {
		if rec := e.Do(&e.Super, http.MethodGet, u.(string), nil); rec.Code != http.StatusOK {
			t.Errorf("related %s = %d", name, rec.Code)
		}
	}
	for q, n := range map[string]float64{
		"?credential__name=reg": 1, "?organization__name=A": 1, "?organization__isnull=true": 1, "?image__startswith=quay.io/x": 1,
		"?managed=true": 0, "?pull=always": 1,
	} {
		if got := e.get(e.AdminA, "execution_environments/"+q)["count"]; got != n {
			t.Errorf("%s: count = %v, want %v", q, got, n)
		}
	}
	if got := e.names(e.AdminA, "organizations/"+id(e.OrgA.ID)+"/execution_environments/"); !reflect.DeepEqual(got, []string{"ee"}) {
		t.Errorf("organization list = %v", got)
	}
	e.status(e.AdminA, http.MethodGet, eesPath+"?credential__inputs=x", nil, http.StatusBadRequest, "")
	// PUT 沒有送出的 organization 與 credential 保留，其他欄位設為預設值。
	self := eesPath + id(int64(m["id"].(float64))) + "/"
	m = want(t, e.Do(&e.AdminA, http.MethodPut, self, obj{"name": "ee", "image": "x"}), http.StatusOK)
	if m["organization"] != float64(e.OrgA.ID) || m["credential"] != float64(c) || m["pull"] != "" {
		t.Errorf("PUT = %v", m)
	}
}

func TestExecutionEnvironmentPermissions(t *testing.T) {
	e := newInvEnv(t)
	const (
		post, patch, del = http.MethodPost, http.MethodPatch, http.MethodDelete
		forbidden        = http.StatusForbidden
		bad              = http.StatusBadRequest
	)
	a, _ := e.ee(e.AdminA, obj{"name": "a"})
	e.ee(e.Super, obj{"name": "b", "organization": e.OrgB.ID})
	g, _ := e.ee(e.Super, obj{"name": "g", "organization": nil})
	const builtin = "AWX EE (latest)"
	for _, c := range []struct {
		u    identity.User
		want []string
	}{
		{e.Super, []string{builtin, "a", "b", "g"}},
		{e.Auditor, []string{builtin, "a", "b", "g"}},
		{e.AdminA, []string{builtin, "a", "g"}},
		{e.MemberA, []string{builtin, "a", "g"}},
		{e.Outsider, []string{builtin, "g"}},
	} {
		if got := e.names(c.u, "execution_environments/"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s sees %v, want %v", c.u.Username, got, c.want)
		}
	}

	body := func(extra obj) obj {
		b := obj{"name": "n", "image": "x"}
		maps.Copy(b, extra)
		return b
	}
	e.status(e.AdminA, post, eesPath, body(nil), forbidden, "") // 全域的只有 superuser
	e.status(e.AdminA, post, eesPath, body(obj{"organization": nil}), forbidden, "")
	e.status(e.AdminA, post, eesPath, body(obj{"organization": e.OrgB.ID}), bad, "Organization matching query does not exist.")
	e.status(e.MemberA, post, eesPath, body(obj{"organization": e.OrgA.ID}), forbidden, "")
	e.status(e.Outsider, post, eesPath, obj{}, forbidden, "")
	e.status(e.AdminA, post, eesPath, obj{}, bad, `"image":["This field is required."]`)

	pathA, pathG := eesPath+a+"/", eesPath+g+"/"
	e.status(e.AdminA, patch, pathG, obj{"image": "evil"}, forbidden, "")
	e.status(e.AdminA, del, pathG, nil, forbidden, "")
	e.status(e.MemberA, patch, pathA, obj{"image": "evil"}, forbidden, "")
	e.status(e.Outsider, patch, pathA, obj{"image": "evil"}, http.StatusNotFound, "")
	e.status(e.AdminA, patch, pathA, obj{"organization": nil}, forbidden, "")
	e.status(e.Super, patch, pathA, obj{"organization": e.OrgB.ID}, bad, "Cannot change the organization of an execution environment")
	e.status(e.Super, patch, pathG, obj{"organization": e.OrgA.ID}, bad, "Cannot change the organization of an execution environment")
	e.status(e.AdminA, patch, pathA, obj{"image": "--privileged"}, bad, "The container image name --privileged is not valid")
	e.status(e.AdminA, patch, pathA, obj{"name": builtin}, bad, "Execution environment with this Name already exists.")
	e.status(e.AdminA, patch, pathA, obj{"pull": "sometimes"}, bad, `\"sometimes\" is not a valid choice.`)

	// credential：看不到的與不存在相同；看得到但沒有 use 是 403；類型要正確。
	ca, cb := e.registry("ra", e.OrgA.ID), e.registry("rb", e.OrgB.ID)
	machine := e.get(e.Super, "credential_types/?namespace=ssh")["results"].([]any)[0].(obj)["id"]
	ssh, _ := e.post(e.AdminA, "credentials/", obj{"name": "ssh", "credential_type": machine, "organization": e.OrgA.ID})
	e.status(e.AdminA, patch, pathA, obj{"credential": cb}, bad, "object does not exist.")
	e.status(e.AdminA, patch, pathA, obj{"credential": num(ssh)}, bad, "Only Container Registry credentials")
	org := rbac.TypeOrganization
	rd, err := e.RBAC.CreateRoleDefinition(t.Context(), nil, rbac.RoleDefinition{Name: "ee editor", ContentType: &org, Permissions: []string{
		rbac.ViewOrganization, rbac.ViewCredential, rbac.AddExecutionEnvironment, rbac.ChangeExecutionEnvironment,
	}})
	if err != nil {
		t.Fatal(err)
	}
	editor := e.User("editor", false)
	e.Assign(rd.Name, editor, &e.OrgA.ID)
	e.status(editor, patch, pathA, obj{"credential": ca}, forbidden, "")
	e.status(editor, post, eesPath, body(obj{"organization": e.OrgA.ID, "credential": ca}), forbidden, "")
	e.status(e.AdminA, patch, pathA, obj{"credential": ca}, http.StatusOK, "")
	e.status(editor, patch, pathA, obj{"credential": ca, "image": "y"}, http.StatusOK, `"image":"y"`) // 沒有更換
	e.status(editor, del, pathA, nil, forbidden, "")

	// 角色只能指派給看得到組織的人，全域的不能指派。
	role, err := e.RBAC.GetRoleDefinitionByName(t.Context(), rbac.ExecutionEnvironmentAdmin)
	if err != nil {
		t.Fatal(err)
	}
	grant := func(u identity.User, target int64, ee string) obj {
		return obj{"role_definition": role.ID, "user": target, "object_id": ee}
	}
	e.status(e.AdminA, post, v2+"role_user_assignments/", grant(e.AdminA, e.Outsider.ID, a), bad, "User must have view permission")
	e.status(e.Super, post, v2+"role_user_assignments/", grant(e.Super, e.MemberA.ID, g), bad, "global Execution Environments")
	e.status(e.Super, post, v2+"role_user_assignments/", grant(e.Super, e.Super.ID, g), bad, "global Execution Environments")
	e.status(e.AdminA, post, v2+"role_user_assignments/", grant(e.AdminA, e.MemberA.ID, a), http.StatusCreated, `"content_type":"awx.executionenvironment"`)
	teamA, teamB := e.Team("ta", e.OrgA), e.Team("tb", e.OrgB)
	team := func(id int64) obj { return obj{"role_definition": role.ID, "team": id, "object_id": a} }
	e.status(e.Super, post, v2+"role_team_assignments/", team(teamB.ID), bad, "Team must have view permission")
	e.status(e.Super, post, v2+"role_team_assignments/", team(teamA.ID), http.StatusCreated, "")
	e.status(e.MemberA, patch, pathA, obj{"image": "z"}, http.StatusOK, "")
	// 改為全域之後，留下的角色指派沒有作用。
	e.status(e.Super, patch, pathA, obj{"organization": nil}, http.StatusOK, "")
	e.status(e.MemberA, patch, pathA, obj{"image": "evil"}, forbidden, "")
	e.status(e.MemberA, del, pathA, nil, forbidden, "")
	e.status(e.Super, del, pathA, nil, http.StatusNoContent, "")
}

func TestOrganizationDefaultEnvironment(t *testing.T) {
	e := newInvEnv(t)
	a, _ := e.ee(e.AdminA, obj{"name": "a"})
	b, _ := e.ee(e.Super, obj{"name": "b", "organization": e.OrgB.ID})
	path := v2 + "organizations/" + id(e.OrgA.ID) + "/"
	const patch, bad = http.MethodPatch, http.StatusBadRequest
	e.status(e.AdminA, patch, path, obj{"default_environment": num(b)}, bad, "object does not exist.") // 看不到
	m := want(t, e.Do(&e.AdminA, patch, path, obj{"default_environment": num(a)}), http.StatusOK)
	if s := m["summary_fields"].(obj)["default_environment"].(obj); s["name"] != "a" || s["image"] != "quay.io/x/ee:1" {
		t.Errorf("summary = %v", s)
	}
	if u := m["related"].(obj)["default_environment"]; u != eesPath+a+"/" {
		t.Errorf("related = %v", u)
	}
	activity := "organizations/" + id(e.OrgA.ID) + "/activity_stream/?operation=update&changes__icontains=default_environment"
	if n := e.get(e.AdminA, activity)["count"]; n != 1.0 {
		t.Errorf("activity count = %v", n)
	}
	if n := e.get(e.AdminA, "organizations/?default_environment__name=a")["count"]; n != 1.0 {
		t.Errorf("filter count = %v", n)
	}
	// superuser 設定的、組織管理者看不到的值可以原樣送回；PUT 沒有送出時保留。
	e.status(e.Super, patch, path, obj{"default_environment": num(b)}, http.StatusOK, "")
	e.status(e.AdminA, patch, path, obj{"default_environment": num(b), "description": "x"}, http.StatusOK, "")
	e.status(e.Super, http.MethodPut, path, obj{"name": "A"}, http.StatusOK, `"default_environment":`+b)
	// gateway 的修改不影響它。
	e.status(e.AdminA, patch, "/api/gateway/v1/organizations/"+id(e.OrgA.ID)+"/", obj{"description": "y"}, http.StatusOK, "")
	e.status(e.AdminA, http.MethodGet, path, nil, http.StatusOK, `"default_environment":`+b)
	// 刪除 execution environment 之後沒有預設。
	e.status(e.Super, http.MethodDelete, eesPath+b+"/", nil, http.StatusNoContent, "")
	e.status(e.AdminA, http.MethodGet, path, nil, http.StatusOK, `"default_environment":null`)
	// 刪除組織會刪除它的 execution environment，即使是其他組織的預設。
	o := e.Org("C")
	c, _ := e.ee(e.Super, obj{"name": "c", "organization": o.ID})
	e.status(e.Super, patch, path, obj{"default_environment": num(c)}, http.StatusOK, "")
	e.status(e.Super, http.MethodDelete, v2+"organizations/"+id(o.ID)+"/", nil, http.StatusNoContent, "")
	e.status(e.AdminA, http.MethodGet, path, nil, http.StatusOK, `"default_environment":null`)
	e.status(e.Super, http.MethodGet, eesPath+c+"/", nil, http.StatusNotFound, "")
}

// 全域的 execution environment 所有人都看得到，但它的稽核紀錄只有 superuser 與 Platform Auditor 看得到。
func TestExecutionEnvironmentActivity(t *testing.T) {
	e := newInvEnv(t)
	a, _ := e.ee(e.AdminA, obj{"name": "a"})
	g, _ := e.ee(e.Super, obj{"name": "g", "organization": nil})
	count := func(u identity.User, ee string) any {
		return e.get(u, "execution_environments/"+ee+"/activity_stream/")["count"]
	}
	for _, c := range []struct {
		u    identity.User
		ee   string
		want float64
	}{{e.MemberA, a, 1}, {e.MemberA, g, 0}, {e.Outsider, g, 0}, {e.Auditor, g, 1}, {e.Super, g, 1}} {
		if got := count(c.u, c.ee); got != c.want {
			t.Errorf("%s: activity of %s = %v, want %v", c.u.Username, c.ee, got, c.want)
		}
	}
	// gateway API 沒有這個端點，連結是 controller API 的網址。
	r := want(t, e.Do(&e.Super, http.MethodGet, "/api/gateway/v1/activitystream/?content_type=awx.executionenvironment&object_id="+a, nil), http.StatusOK)["results"].([]any)
	if len(r) != 1 {
		t.Fatalf("gateway entries = %v", r)
	}
	for _, u := range r[0].(obj)["related"].(obj) {
		if rec := e.Do(&e.Super, http.MethodGet, u.(string), nil); rec.Code != http.StatusOK {
			t.Errorf("gateway related %v = %d", u, rec.Code)
		}
	}
}
