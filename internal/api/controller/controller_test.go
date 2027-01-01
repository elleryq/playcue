package controller_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

const (
	v2     = "/api/v2/"
	denied = "You do not have permission to perform this action."
)

var (
	want  = apitest.Want
	names = apitest.Names
	keys  = apitest.Keys
	id    = apitest.ID
)

// relatedKeys 回傳回應中 related 的 key，依出現的順序。
func relatedKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var m struct {
		Related json.RawMessage `json:"related"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return keys(t, m.Related)
}

func TestRoot(t *testing.T) {
	e := apitest.New(t)
	for _, prefix := range []string{v2, "/api/controller/v2/"} {
		rec := e.Do(nil, http.MethodGet, prefix, nil)
		m := want(t, rec, http.StatusOK)
		if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
			"ping", "settings", "me", "organizations", "users", "execution_environments", "projects", "project_updates", "teams", "credentials", "credential_types", "tokens", "inventory", "groups", "hosts", "job_templates", "jobs", "ad_hoc_commands", "activity_stream", "role_definitions", "role_user_assignments", "role_team_assignments",
		}) {
			t.Errorf("%s keys = %v", prefix, got)
		}
		if m["users"] != prefix+"users/" {
			t.Errorf("%s users = %v", prefix, m["users"])
		}
	}
	want(t, e.Do(nil, http.MethodGet, v2+"users/", nil), http.StatusUnauthorized)

	m := want(t, e.Do(&e.MemberA, http.MethodGet, v2+"me/", nil), http.StatusOK)
	if got := names(t, m, "username"); !reflect.DeepEqual(got, []string{"memberA"}) || m["count"].(float64) != 1 {
		t.Errorf("me = %v", m)
	}
	// 物件的 url 與請求使用相同的前綴。
	m = want(t, e.Do(&e.MemberA, http.MethodGet, "/api/controller/v2/me/", nil), http.StatusOK)
	if u := m["results"].([]any)[0].(map[string]any)["url"]; u != "/api/controller/v2/users/"+id(e.MemberA.ID)+"/" {
		t.Errorf("url = %v", u)
	}

	// 列表的結果不帶 named_url（只在詳細頁）。
	if r := m["results"].([]any)[0].(map[string]any)["related"].(map[string]any); r["named_url"] != nil {
		t.Errorf("me related = %v", r)
	}
	// 沒有憑證時是 401，challenge 與 controller API 的其他端點相同。
	if rec := e.Do(nil, http.MethodGet, v2+"me/", nil); rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" || rec.Header().Get("WWW-Authenticate") == "Session" {
		t.Errorf("me without credentials = %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// 與 users/ 的列表相同：查詢參數有作用、不合法的參數回 400（#71）。
	if m := want(t, e.Do(&e.MemberA, http.MethodGet, v2+"me/?username=memberA", nil), http.StatusOK); m["count"].(float64) != 1 {
		t.Errorf("me?username=memberA = %v", m)
	}
	if m := want(t, e.Do(&e.MemberA, http.MethodGet, v2+"me/?username=adminA", nil), http.StatusOK); m["count"].(float64) != 0 {
		t.Errorf("me?username=adminA = %v", m)
	}
	want(t, e.Do(&e.MemberA, http.MethodGet, v2+"me/?page=2", nil), http.StatusNotFound)
	want(t, e.Do(&e.MemberA, http.MethodGet, v2+"me/?order_by=nope", nil), http.StatusBadRequest)
	want(t, e.Do(&e.MemberA, http.MethodGet, v2+"me/?password=x", nil), http.StatusForbidden)
	// OPTIONS：GET 的欄位資訊、types、search_fields、max_page_size，沒有 POST。
	m = want(t, e.Do(&e.MemberA, http.MethodOptions, v2+"me/", nil), http.StatusOK)
	actions, _ := m["actions"].(map[string]any)
	get, _ := actions["GET"].(map[string]any)
	if _, ok := get["username"]; !ok || actions["POST"] != nil {
		t.Errorf("me OPTIONS actions = %v", actions)
	}
	if !reflect.DeepEqual(m["types"], []any{"user"}) || m["search_fields"] == nil || m["max_page_size"] == nil {
		t.Errorf("me OPTIONS = %v", m)
	}
}

func TestOrganizations(t *testing.T) {
	e := apitest.New(t)

	// 建立：權限在欄位驗證之前檢查。
	want(t, e.Do(&e.AdminA, http.MethodPost, v2+"organizations/", map[string]any{"name": ""}), http.StatusForbidden)
	rec := e.Do(&e.Super, http.MethodPost, v2+"organizations/", map[string]any{"name": "D", "description": "d", "max_hosts": 3})
	m := want(t, rec, http.StatusCreated)
	wantKeys := []string{
		"id", "type", "url", "related", "summary_fields", "created", "modified",
		"name", "description", "max_hosts", "custom_virtualenv", "default_environment", "opa_query_path",
	}
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("keys = %v", got)
	}
	d := id(int64(m["id"].(float64)))
	if m["type"] != "organization" || m["max_hosts"].(float64) != 3 || m["custom_virtualenv"] != nil || m["opa_query_path"] != nil {
		t.Errorf("created = %v", m)
	}
	if got := relatedKeys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{"named_url", "created_by", "modified_by", "users", "admins", "teams", "credentials", "projects", "inventories", "job_templates", "execution_environments", "activity_stream"}) {
		t.Errorf("related keys = %v", got)
	}
	if rel := m["related"].(map[string]any); rel["named_url"] != v2+"organizations/D/" || rel["admins"] != v2+"organizations/"+d+"/admins/" {
		t.Errorf("related = %v", rel)
	}
	if sf := m["summary_fields"].(map[string]any); sf["created_by"].(map[string]any)["username"] != "super" {
		t.Errorf("summary_fields = %v", sf)
	}
	// 列表中沒有 named_url（AWX 只在詳細頁與建立的回應中輸出）。
	rec = e.Do(&e.Super, http.MethodGet, v2+"organizations/?name=D", nil)
	var page struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Results) != 1 {
		t.Fatalf("list = %s, %v", rec.Body, err)
	}
	if got := relatedKeys(t, page.Results[0]); !reflect.DeepEqual(got, []string{"created_by", "modified_by", "users", "admins", "teams", "credentials", "projects", "inventories", "job_templates", "execution_environments", "activity_stream"}) {
		t.Errorf("list related keys = %v", got)
	}

	a := v2 + "organizations/" + id(e.OrgA.ID) + "/"
	// max_hosts 只有 superuser 能改；欄位本身有錯時是欄位錯誤。
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, a, map[string]any{"max_hosts": 5}), http.StatusBadRequest)
	if !reflect.DeepEqual(m, map[string]any{"__all__": []any{"Cannot change max_hosts."}}) {
		t.Errorf("max_hosts by admin = %v", m)
	}
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, a, map[string]any{"max_hosts": -1}), http.StatusBadRequest)
	if m["max_hosts"] == nil {
		t.Errorf("negative max_hosts = %v", m)
	}
	want(t, e.Do(&e.AdminA, http.MethodPatch, a, map[string]any{"max_hosts": 0, "description": "x"}), http.StatusOK)
	m = want(t, e.Do(&e.Super, http.MethodPatch, a, map[string]any{"max_hosts": "5"}), http.StatusOK)
	if m["max_hosts"].(float64) != 5 || m["description"] != "x" {
		t.Errorf("patched = %v", m)
	}
	// PUT 時沒有出現的 max_hosts 是預設值 0：對組織管理者來說是修改。
	want(t, e.Do(&e.AdminA, http.MethodPut, a, map[string]any{"name": "A"}), http.StatusBadRequest)
	// PUT 把 description 設回預設值。
	m = want(t, e.Do(&e.Super, http.MethodPut, a, map[string]any{"name": "A", "max_hosts": 5}), http.StatusOK)
	if m["description"] != "" {
		t.Errorf("PUT description = %v", m["description"])
	}

	// default_environment：null 與不存在的 id；其他見 TestOrganizationDefaultEnvironment。
	want(t, e.Do(&e.AdminA, http.MethodPatch, a, map[string]any{"default_environment": nil}), http.StatusOK)
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, a, map[string]any{"default_environment": 9999}), http.StatusBadRequest)
	if !reflect.DeepEqual(m["default_environment"], []any{`Invalid pk "9999" - object does not exist.`}) {
		t.Errorf("default_environment = %v", m)
	}
	// 字串欄位接受 null，視為空字串。
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, a, map[string]any{"name": nil}), http.StatusBadRequest)
	if !reflect.DeepEqual(m["name"], []any{"This field may not be blank."}) {
		t.Errorf("null name = %v", m)
	}

	want(t, e.Do(&e.MemberA, http.MethodPatch, a, map[string]any{"description": "x"}), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodPatch, v2+"organizations/"+id(e.OrgB.ID)+"/", map[string]any{}), http.StatusNotFound)
	want(t, e.Do(&e.MemberA, http.MethodDelete, a, nil), http.StatusForbidden)
	want(t, e.Do(&e.Super, http.MethodDelete, v2+"organizations/"+d+"/", nil), http.StatusNoContent)
}

func TestTeams(t *testing.T) {
	e := apitest.New(t)

	rec := e.Do(&e.AdminA, http.MethodPost, v2+"teams/", map[string]any{"name": "T1", "organization": e.OrgA.ID})
	m := want(t, rec, http.StatusCreated)
	wantKeys := []string{"id", "type", "url", "related", "summary_fields", "created", "modified", "name", "description", "organization"}
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("keys = %v", got)
	}
	t1 := id(int64(m["id"].(float64)))
	if got := relatedKeys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{"named_url", "created_by", "modified_by", "users", "credentials", "activity_stream", "organization"}) {
		t.Errorf("related keys = %v", got)
	}
	if rel := m["related"].(map[string]any); rel["named_url"] != v2+"teams/T1++A/" {
		t.Errorf("related = %v", rel)
	}
	var sf struct {
		SummaryFields json.RawMessage `json:"summary_fields"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sf)
	if got := keys(t, sf.SummaryFields); !reflect.DeepEqual(got, []string{"organization", "created_by", "modified_by"}) {
		t.Errorf("summary_fields keys = %v", got)
	}
	if org := m["summary_fields"].(map[string]any)["organization"].(map[string]any); org["name"] != "A" || org["description"] != "" {
		t.Errorf("summary organization = %v", org)
	}
	want(t, e.Do(&e.MemberA, http.MethodGet, v2+"teams/T1++A/", nil), http.StatusOK)

	// 權限在欄位驗證之前，以請求的原始內容檢查（非 superuser）。
	for _, c := range []struct {
		name   string
		u      identity.User
		body   map[string]any
		status int
		detail string
	}{
		{"bad organization", e.AdminA, map[string]any{"name": "x", "organization": "abc"}, 400, "Bad data found in related field organization."},
		{"missing organization", e.AdminA, map[string]any{"name": "x", "organization": 9999}, 400, "Organization matching query does not exist."},
		{"invisible organization", e.AdminA, map[string]any{"name": "x", "organization": e.OrgB.ID}, 400, "Organization matching query does not exist."},
		{"auditor, missing organization", e.Auditor, map[string]any{"name": "x", "organization": 9999}, 400, "Organization matching query does not exist."},
		{"empty body without any organization", e.Outsider, map[string]any{}, 403, denied},
		{"no add_team", e.MemberA, map[string]any{"name": "", "organization": e.OrgA.ID}, 403, denied},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := want(t, e.Do(&c.u, http.MethodPost, v2+"teams/", c.body), c.status)
			if m["detail"] != c.detail {
				t.Errorf("body = %v", m)
			}
		})
	}
	// 看得到任一個組織時，空的請求進行欄位驗證。
	m = want(t, e.Do(&e.MemberA, http.MethodPost, v2+"teams/", map[string]any{}), http.StatusBadRequest)
	if m["organization"] == nil {
		t.Errorf("empty create = %v", m)
	}
	// superuser 只有欄位驗證。
	m = want(t, e.Do(&e.Super, http.MethodPost, v2+"teams/", map[string]any{"name": "x", "organization": "abc"}), http.StatusBadRequest)
	if m["organization"] == nil {
		t.Errorf("super bad organization = %v", m)
	}
	// 同一個組織中名稱重複。
	m = want(t, e.Do(&e.Super, http.MethodPost, v2+"teams/", map[string]any{"name": "T1", "organization": e.OrgA.ID}), http.StatusBadRequest)
	if !reflect.DeepEqual(m["__all__"], []any{"Team with this Organization and Name already exists."}) {
		t.Errorf("duplicate = %v", m)
	}

	// 非 superuser 不能把團隊移到其他組織。
	path := v2 + "teams/" + t1 + "/"
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, path, map[string]any{"organization": e.OrgB.ID}), http.StatusForbidden)
	if m["detail"] != "Unable to change organization on a team." {
		t.Errorf("move by admin = %v", m)
	}
	want(t, e.Do(&e.AdminA, http.MethodPatch, path, map[string]any{"organization": e.OrgA.ID, "description": "d"}), http.StatusOK)
	m = want(t, e.Do(&e.AdminA, http.MethodPut, path, map[string]any{"name": "T1", "organization": e.OrgA.ID}), http.StatusOK)
	if m["description"] != "" {
		t.Errorf("PUT description = %v", m["description"])
	}
	m = want(t, e.Do(&e.Super, http.MethodPatch, path, map[string]any{"organization": e.OrgB.ID}), http.StatusOK)
	if m["organization"].(float64) != float64(e.OrgB.ID) {
		t.Errorf("move by super = %v", m)
	}

	// organizations/<id>/teams/：組織固定為父物件；權限在欄位驗證之前。
	sub := v2 + "organizations/" + id(e.OrgA.ID) + "/teams/"
	want(t, e.Do(&e.MemberA, http.MethodPost, sub, map[string]any{"name": ""}), http.StatusForbidden)
	m = want(t, e.Do(&e.AdminA, http.MethodPost, sub, map[string]any{"name": "T2", "organization": e.OrgB.ID}), http.StatusCreated)
	if m["organization"].(float64) != float64(e.OrgA.ID) {
		t.Errorf("sublist create = %v", m)
	}
	m = want(t, e.Do(&e.MemberA, http.MethodGet, sub, nil), http.StatusOK)
	if got := names(t, m, "name"); !reflect.DeepEqual(got, []string{"T2"}) {
		t.Errorf("organization teams = %v", got)
	}
	want(t, e.Do(&e.AdminA, http.MethodPost, sub, map[string]any{"id": 1}), http.StatusMethodNotAllowed)
}

func TestUsers(t *testing.T) {
	e := apitest.New(t)
	u := func(x identity.User) string { return v2 + "users/" + id(x.ID) + "/" }

	rec := e.Do(&e.Super, http.MethodGet, u(e.Auditor), nil)
	m := want(t, rec, http.StatusOK)
	wantKeys := []string{
		"id", "type", "url", "related", "summary_fields", "created", "modified",
		"username", "first_name", "last_name", "email", "is_superuser", "is_system_auditor", "password", "last_login",
	}
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("keys = %v", got)
	}
	if m["type"] != "user" || m["password"] != "$encrypted$" || m["is_system_auditor"] != true {
		t.Errorf("user = %v", m)
	}
	if got := relatedKeys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{"named_url", "teams", "organizations", "admin_of_organizations", "credentials", "activity_stream", "tokens", "personal_tokens"}) {
		t.Errorf("related keys = %v", got)
	}

	// 建立：只有 superuser。
	want(t, e.Do(&e.AdminA, http.MethodPost, v2+"users/", map[string]any{"username": "x", "password": "p"}), http.StatusForbidden)
	want(t, e.Do(&e.Outsider, http.MethodPost, v2+"users/", map[string]any{}), http.StatusForbidden)
	m = want(t, e.Do(&e.AdminA, http.MethodPost, v2+"users/", map[string]any{}), http.StatusBadRequest)
	if m["username"] == nil || !reflect.DeepEqual(m["password"], []any{"Password required for new User."}) {
		t.Errorf("empty create by admin = %v", m)
	}
	m = want(t, e.Do(&e.Super, http.MethodPost, v2+"users/", map[string]any{"username": "x", "password": strings.Repeat("p", 129)}), http.StatusBadRequest)
	if !reflect.DeepEqual(m["password"], []any{"Password max length is 128"}) {
		t.Errorf("long password = %v", m)
	}
	rec = e.Do(&e.Super, http.MethodPost, v2+"users/", map[string]any{"username": "carol", "password": " p ", "is_system_auditor": true})
	m = want(t, rec, http.StatusCreated)
	if m["is_system_auditor"] != true || rec.Header().Get("Location") != v2+"users/"+id(int64(m["id"].(float64)))+"/" {
		t.Errorf("created = %v", m)
	}
	if _, err := e.IDs.Authenticate(t.Context(), "carol", " p "); err != nil {
		t.Errorf("password with spaces: %v", err)
	}
	// $encrypted$ 建立沒有密碼的使用者。
	want(t, e.Do(&e.Super, http.MethodPost, v2+"users/", map[string]any{"username": "dave", "password": "$encrypted$"}), http.StatusCreated)
	if _, err := e.IDs.Authenticate(t.Context(), "dave", "$encrypted$"); err == nil {
		t.Error("dave can log in with $encrypted$")
	}

	// 修改：password 的空字串與 $encrypted$ 不修改。
	for _, pw := range []string{"", "$encrypted$"} {
		want(t, e.Do(&e.AdminA, http.MethodPatch, u(e.MemberA), map[string]any{"password": pw}), http.StatusOK)
		if _, err := e.IDs.Authenticate(t.Context(), "memberA", apitest.Password); err != nil {
			t.Errorf("password %q changed the password: %v", pw, err)
		}
	}
	// null 的字串欄位是空字串、布林欄位是 false。
	want(t, e.Do(&e.AdminA, http.MethodPatch, u(e.MemberA), map[string]any{"first_name": "M"}), http.StatusOK)
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, u(e.MemberA), map[string]any{"first_name": nil, "is_superuser": nil}), http.StatusOK)
	if m["first_name"] != "" || m["is_superuser"] != false {
		t.Errorf("null fields = %v", m)
	}

	// Platform Auditor 只有 superuser 能設定；PUT 沒有帶上時保留原本的值。
	m = want(t, e.Do(&e.Super, http.MethodPatch, u(e.MemberA), map[string]any{"is_system_auditor": true}), http.StatusOK)
	if m["is_system_auditor"] != true {
		t.Errorf("auditor set = %v", m)
	}
	m = want(t, e.Do(&e.Super, http.MethodPut, u(e.MemberA), map[string]any{"username": "memberA"}), http.StatusOK)
	if m["is_system_auditor"] != true {
		t.Errorf("PUT dropped auditor = %v", m)
	}
	// is_system_auditor 不接受 null 與空字串，不會因此移除 Platform Auditor。
	for v, msg := range map[any]string{nil: "This field may not be null.", "": "Must be a valid boolean."} {
		m = want(t, e.Do(&e.Super, http.MethodPatch, u(e.MemberA), map[string]any{"is_system_auditor": v}), http.StatusBadRequest)
		if !reflect.DeepEqual(m, map[string]any{"is_system_auditor": []any{msg}}) {
			t.Errorf("is_system_auditor %#v = %v", v, m)
		}
	}
	m = want(t, e.Do(&e.Super, http.MethodPatch, u(e.MemberA), map[string]any{"is_system_auditor": false}), http.StatusOK)
	if m["is_system_auditor"] != false {
		t.Errorf("auditor unset = %v", m)
	}

	// PUT 沒有帶上 is_superuser 時保留原本的值（AWX 會設為 false，ADR 0028）。
	super2 := e.User("super2", true)
	m = want(t, e.Do(&e.Super, http.MethodPut, u(super2), map[string]any{"username": "super2", "first_name": "S"}), http.StatusOK)
	if m["is_superuser"] != true || m["first_name"] != "S" {
		t.Errorf("PUT superuser = %v", m)
	}

	// 刪除：不能刪除自己；看得到但沒有權限時 403。
	m = want(t, e.Do(&e.Super, http.MethodDelete, u(e.Super), nil), http.StatusForbidden)
	if m["detail"] != "Cannot delete user." {
		t.Errorf("superuser deletes self = %v", m)
	}
	want(t, e.Do(&e.AdminA, http.MethodDelete, u(e.AdminA), nil), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodDelete, u(e.Auditor), nil), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodDelete, u(e.MemberA), nil), http.StatusNoContent)
}

// 修改使用者時依 AWX 的順序回應：can_change（原始內容）、update_filter（原始內容）、欄位驗證。
func TestUserUpdateOrder(t *testing.T) {
	long := strings.Repeat("x", 151)
	cases := []struct {
		name   string
		actor  func(e *apitest.Env) identity.User
		target func(e *apitest.Env) identity.User
		body   map[string]any
		status int
		want   map[string]any
	}{
		{
			"is_superuser true before field errors", self, self,
			map[string]any{"is_superuser": true, "last_name": long}, 403, map[string]any{"detail": denied},
		},
		{
			"auditor for others", admin, self,
			map[string]any{"is_system_auditor": "true"}, 403, map[string]any{"detail": denied},
		},
		{
			"update_filter before field errors", self, self,
			map[string]any{"username": "m2", "email": "x@example.com", "last_name": long}, 403,
			map[string]any{"detail": "Cannot change username, email."},
		},
		{
			"own auditor", self, self,
			map[string]any{"is_system_auditor": true}, 403, map[string]any{"detail": "Cannot change is_system_auditor."},
		},
		{
			"raw values compared with their type", self, self,
			map[string]any{"is_superuser": "false"}, 403, map[string]any{"detail": "Cannot change is_superuser."},
		},
		{
			"numbers equal booleans", self, self,
			map[string]any{"is_superuser": 0, "is_system_auditor": 0, "first_name": "M"}, 200, nil,
		},
		{
			"unchanged values", self, self,
			map[string]any{"username": "memberA", "email": "", "is_superuser": false, "is_system_auditor": false, "first_name": "M"}, 200, nil,
		},
		{
			"field errors after the filter", self, self,
			map[string]any{"username": "memberA", "first_name": long}, 400,
			map[string]any{"first_name": []any{"Ensure this field has no more than 150 characters."}},
		},
		{
			"admin changes username and email", admin, self,
			map[string]any{"username": "bad name", "email": "bad"}, 400,
			map[string]any{
				"username": []any{"Enter a valid username. This value may contain only letters, numbers, and @/./+/-/_ characters."},
				"email":    []any{"Enter a valid email address."},
			},
		},
		{
			"cannot change others", self, admin,
			map[string]any{"first_name": "x"}, 403, map[string]any{"detail": denied},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := apitest.New(t)
			actor, target := c.actor(e), c.target(e)
			m := want(t, e.Do(&actor, http.MethodPatch, v2+"users/"+id(target.ID)+"/", c.body), c.status)
			if c.want != nil && !reflect.DeepEqual(m, c.want) {
				t.Errorf("body = %v, want %v", m, c.want)
			}
		})
	}
}

func self(e *apitest.Env) identity.User  { return e.MemberA }
func admin(e *apitest.Env) identity.User { return e.AdminA }

// 交易中以鎖住後的 target 與 actor、解析後的值重新檢查：預先檢查通過之後、取得鎖之前發生的變更要擋下。
func TestUserChangesRecheckedUnderLock(t *testing.T) {
	const (
		loseAdmin = "DELETE FROM role_user_assignments WHERE user_id = $1"
		demote    = "UPDATE users SET is_superuser = false WHERE id = $1"
	)
	// 取消 superuser 之後仍是組織 A 的管理者，能修改 memberA 的其他欄位。
	super2 := func(e *apitest.Env) identity.User {
		u := e.User("super2", true)
		e.Assign(rbac.OrganizationAdmin, u, &e.OrgA.ID)
		return u
	}
	member := func(e *apitest.Env) string { return v2 + "users/" + id(e.MemberA.ID) + "/" }
	list := func(*apitest.Env) string { return v2 + "users/" }
	cases := []struct {
		name   string
		actor  func(e *apitest.Env) identity.User
		sql    string // 在持有 memberA 的鎖的交易中執行，$1 為 actor 的 id
		method string
		path   func(e *apitest.Env) string
		body   any
		detail string
	}{
		{"actor loses admin", admin, loseAdmin, http.MethodPatch, member, map[string]any{"email": "x@example.com"}, denied},
		{
			"target renamed", self, "UPDATE users SET username = 'renamed' WHERE id = $1", http.MethodPatch, member,
			map[string]any{"username": "memberA"}, "Cannot change username.",
		},
		{"is_superuser by a demoted superuser", super2, demote, http.MethodPatch, member, map[string]any{"is_superuser": true}, "Cannot change is_superuser."},
		{
			"is_system_auditor by a demoted superuser", super2, demote, http.MethodPatch, member,
			map[string]any{"is_system_auditor": true}, "Cannot change is_system_auditor.",
		},
		{"create by a demoted superuser", super2, demote, http.MethodPost, list, map[string]any{"username": "x", "password": "p"}, denied},
		{"delete after losing admin", admin, loseAdmin, http.MethodDelete, member, nil, denied},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := apitest.New(t)
			actor := c.actor(e)
			ctx := t.Context()
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", e.MemberA.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, c.sql, actor.ID); err != nil {
				t.Fatal(err)
			}
			done := e.Async(&actor, c.method, c.path(e), c.body)
			e.WaitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			m := want(t, e.Await(done), http.StatusForbidden)
			if m["detail"] != c.detail {
				t.Errorf("detail = %v", m["detail"])
			}
			// 沒有寫入任何變更。
			u, err := e.IDs.GetUser(ctx, e.MemberA.ID)
			if err != nil || u.IsSuperuser || u.Email != "" {
				t.Errorf("memberA = %+v, %v", u, err)
			}
			if a, err := e.RBAC.PlatformAuditors(ctx, []int64{e.MemberA.ID}); err != nil || len(a) != 0 {
				t.Errorf("auditors = %v, %v", a, err)
			}
			var n int
			if err := e.Pool.QueryRow(ctx, "SELECT count(*) FROM users WHERE username = 'x'").Scan(&n); err != nil || n != 0 {
				t.Errorf("created users = %d, %v", n, err)
			}
		})
	}
}

// MANAGE_ORGANIZATION_AUTH 為 false 時，只有 superuser 能寫入團隊（AWX 的 TeamAccess）。
func TestTeamsManageOrganizationAuth(t *testing.T) {
	e := apitest.New(t)
	tm := e.Team("T", e.OrgA)
	list, path := v2+"teams/", v2+"teams/"+id(tm.ID)+"/"
	sub := v2 + "organizations/" + id(e.OrgA.ID) + "/teams/"
	actions := func(u identity.User, p, method string) bool {
		t.Helper()
		m := want(t, e.Do(&u, http.MethodOptions, p, nil), http.StatusOK)
		_, ok := m["actions"].(map[string]any)[method]
		return ok
	}
	if !actions(e.AdminA, path, "PUT") || !actions(e.AdminA, sub, "POST") {
		t.Error("admin cannot write teams by default")
	}
	e.Setting("MANAGE_ORGANIZATION_AUTH", false)

	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, list, map[string]any{"name": "x", "organization": e.OrgA.ID}},
		// 設定先於組織的檢查。
		{http.MethodPost, list, map[string]any{"name": "x", "organization": "abc"}},
		{http.MethodPost, sub, map[string]any{"name": "x"}},
		{http.MethodPatch, path, map[string]any{"description": "x"}},
		{http.MethodPut, path, map[string]any{"name": "T", "organization": e.OrgA.ID}},
		{http.MethodDelete, path, nil},
	} {
		m := want(t, e.Do(&e.AdminA, c.method, c.path, c.body), http.StatusForbidden)
		if m["detail"] != denied {
			t.Errorf("%s %s = %v", c.method, c.path, m)
		}
	}
	// 移動組織的訊息先於設定。
	m := want(t, e.Do(&e.AdminA, http.MethodPatch, path, map[string]any{"organization": e.OrgB.ID}), http.StatusForbidden)
	if m["detail"] != "Unable to change organization on a team." {
		t.Errorf("move = %v", m)
	}
	if actions(e.AdminA, path, "PUT") || actions(e.AdminA, sub, "POST") {
		t.Error("OPTIONS lists write actions with MANAGE_ORGANIZATION_AUTH=false")
	}
	// 沒有資料時 AWX 不看設定：OPTIONS 仍列出 POST，空的 POST 進行欄位驗證。
	if !actions(e.AdminA, list, "POST") {
		t.Error("teams/ OPTIONS without POST")
	}
	want(t, e.Do(&e.AdminA, http.MethodPost, list, map[string]any{}), http.StatusBadRequest)

	want(t, e.Do(&e.Super, http.MethodPost, sub, map[string]any{"name": "x"}), http.StatusCreated)
	want(t, e.Do(&e.Super, http.MethodPatch, path, map[string]any{"description": "x"}), http.StatusOK)
	want(t, e.Do(&e.Super, http.MethodDelete, path, nil), http.StatusNoContent)
}

func TestSubLists(t *testing.T) {
	e := apitest.New(t)
	tm := e.Team("T", e.OrgA)
	e.Assign(rbac.TeamMember, e.MemberA, &tm.ID)
	e.Assign(rbac.TeamAdmin, e.Outsider, &tm.ID)

	org := v2 + "organizations/" + id(e.OrgA.ID) + "/"
	for _, c := range []struct {
		path, field string
		want        []string
	}{
		{org + "users/", "username", []string{"memberA"}},
		{org + "admins/", "username", []string{"adminA"}},
		{v2 + "teams/" + id(tm.ID) + "/users/", "username", []string{"memberA"}},
		{v2 + "users/" + id(e.MemberA.ID) + "/organizations/", "name", []string{"A"}},
		{v2 + "users/" + id(e.AdminA.ID) + "/organizations/", "name", nil},
		{v2 + "users/" + id(e.AdminA.ID) + "/admin_of_organizations/", "name", []string{"A"}},
		{v2 + "users/" + id(e.MemberA.ID) + "/teams/", "name", []string{"T"}},
		{v2 + "users/" + id(e.Outsider.ID) + "/teams/", "name", []string{"T"}},
	} {
		m := want(t, e.Do(&e.Super, http.MethodGet, c.path, nil), http.StatusOK)
		if got := names(t, m, c.field); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s = %v, want %v", c.path, got, c.want)
		}
	}

	// 經由團隊取得的角色不算成員，看不到的子物件不列出。
	orgType := rbac.TypeOrganization
	viewer, err := e.RBAC.CreateRoleDefinition(t.Context(), nil, rbac.RoleDefinition{
		Name: "Org Viewer", ContentType: &orgType, Permissions: []string{rbac.ViewOrganization},
	})
	if err != nil {
		t.Fatal(err)
	}
	orgC := e.Org("C")
	if _, err := e.RBAC.AssignTeam(t.Context(), nil, viewer.ID, tm.ID, &orgC.ID); err != nil {
		t.Fatal(err)
	}
	want(t, e.Do(&e.MemberA, http.MethodGet, v2+"organizations/"+id(orgC.ID)+"/", nil), http.StatusOK)
	e.Assign(rbac.OrganizationMember, e.Outsider, &e.OrgA.ID)
	e.Assign(rbac.OrganizationMember, e.Outsider, &e.OrgB.ID)
	for _, c := range []struct {
		u    identity.User
		path string
		want []string
	}{
		{e.Super, v2 + "users/" + id(e.MemberA.ID) + "/organizations/", []string{"A"}},
		{e.Super, v2 + "organizations/" + id(orgC.ID) + "/users/", nil},
		{e.Super, v2 + "users/" + id(e.Outsider.ID) + "/organizations/", []string{"A", "B"}},
		{e.MemberA, v2 + "users/" + id(e.Outsider.ID) + "/organizations/", []string{"A"}},
	} {
		field := "name"
		if strings.HasSuffix(c.path, "/users/") {
			field = "username"
		}
		m := want(t, e.Do(&c.u, http.MethodGet, c.path, nil), http.StatusOK)
		if got := names(t, m, field); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s by %s = %v, want %v", c.path, c.u.Username, got, c.want)
		}
	}

	// 父物件看不到時 404；使用者的組織與團隊列表唯讀，同 AWX。
	want(t, e.Do(&e.MemberA, http.MethodGet, v2+"organizations/"+id(e.OrgB.ID)+"/users/", nil), http.StatusNotFound)
	for _, p := range []string{"organizations/", "admin_of_organizations/", "teams/"} {
		want(t, e.Do(&e.Super, http.MethodPost, v2+"users/"+id(e.MemberA.ID)+"/"+p, map[string]any{"id": e.OrgB.ID}), http.StatusMethodNotAllowed)
	}
}

func TestOptions(t *testing.T) {
	e := apitest.New(t)
	methods := func(u identity.User, path string) []string {
		t.Helper()
		m := want(t, e.Do(&u, http.MethodOptions, path, nil), http.StatusOK)
		var out []string
		for _, k := range []string{"GET", "POST", "PUT"} {
			if _, ok := m["actions"].(map[string]any)[k]; ok {
				out = append(out, k)
			}
		}
		return out
	}
	org := v2 + "organizations/" + id(e.OrgA.ID) + "/"
	for _, c := range []struct {
		u    identity.User
		path string
		want []string
	}{
		{e.Super, v2 + "users/", []string{"GET", "POST"}},
		{e.AdminA, v2 + "users/", []string{"GET", "POST"}},
		{e.MemberA, v2 + "users/", []string{"GET"}},
		{e.MemberA, v2 + "teams/", []string{"GET", "POST"}},
		{e.Outsider, v2 + "teams/", []string{"GET"}},
		{e.AdminA, v2 + "organizations/", []string{"GET"}},
		{e.AdminA, org, []string{"GET", "PUT"}},
		{e.MemberA, org, []string{"GET"}},
		// 子端點的 POST 依使用者對父物件的權限。
		{e.Super, org + "teams/", []string{"GET", "POST"}},
		{e.AdminA, org + "teams/", []string{"GET", "POST"}},
		{e.MemberA, org + "teams/", []string{"GET"}},
		{e.Auditor, org + "teams/", []string{"GET"}},
		{e.Super, org + "users/", []string{"GET", "POST"}},
		{e.AdminA, org + "users/", []string{"GET", "POST"}},
		{e.AdminA, org + "admins/", []string{"GET", "POST"}},
		{e.MemberA, org + "users/", []string{"GET"}},
	} {
		if got := methods(c.u, c.path); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s actions = %v, want %v", c.u.Username, c.path, got, c.want)
		}
	}

	// 子端點的父物件看不到或不存在時 404。
	for _, p := range []string{id(e.OrgB.ID), "9999"} {
		want(t, e.Do(&e.AdminA, http.MethodOptions, v2+"organizations/"+p+"/teams/", nil), http.StatusNotFound)
	}
	// 沒有存在資料庫的欄位不能篩選。
	m := want(t, e.Do(&e.Super, http.MethodOptions, v2+"organizations/", nil), http.StatusOK)
	fields := m["actions"].(map[string]any)["GET"].(map[string]any)
	for name, info := range fields {
		filterable := info.(map[string]any)["filterable"] == true
		status := e.Do(&e.Super, http.MethodGet, v2+"organizations/?"+name+"__isnull=false", nil).Code
		if filterable != (status == http.StatusOK) {
			t.Errorf("organizations %s: filterable = %t, filter status = %d", name, filterable, status)
		}
	}

	rec := e.Do(&e.Super, http.MethodOptions, v2+"users/", nil)
	m = want(t, rec, http.StatusOK)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{"name", "description", "renders", "parses", "actions", "types", "search_fields", "max_page_size"}) {
		t.Errorf("metadata keys = %v", got)
	}
	post := m["actions"].(map[string]any)["POST"].(map[string]any)
	if _, ok := post["id"]; ok {
		t.Errorf("POST lists read-only id: %v", post["id"])
	}
	if pw := post["password"].(map[string]any); pw["default"] != "" || pw["help_text"] != "Field used to change the password." {
		t.Errorf("password = %v", pw)
	}
	get := m["actions"].(map[string]any)["GET"].(map[string]any)
	if typ := get["type"].(map[string]any); !reflect.DeepEqual(typ["choices"], []any{[]any{"user", "User"}}) {
		t.Errorf("type = %v", typ)
	}
}

// 資料庫中已存的值不符合目前的規則時，PATCH 其他欄位與密碼仍然成功；送出的欄位仍然驗證（#68）。
func TestUserPatchWithStoredInvalidValue(t *testing.T) {
	e := apitest.New(t)
	if _, err := e.Pool.Exec(t.Context(), "UPDATE users SET email = 'not-an-email' WHERE id = $1", e.MemberA.ID); err != nil {
		t.Fatal(err)
	}
	path := v2 + "users/" + id(e.MemberA.ID) + "/"
	version := func() (v int64) {
		if err := e.Pool.QueryRow(t.Context(), "SELECT password_version FROM users WHERE id = $1", e.MemberA.ID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := version()
	m := want(t, e.Do(&e.Super, http.MethodPatch, path, map[string]any{"first_name": "M", "password": "new password"}), http.StatusOK)
	if m["first_name"] != "M" {
		t.Errorf("PATCH first_name = %v", m)
	}
	if after := version(); after != before+1 {
		t.Errorf("password_version = %d, want %d (password changed)", after, before+1)
	}
	// 送出的欄位一律驗證，包括送出與已存相同的不合法值（core 不檢查，由 API 層擋下）。
	for _, email := range []string{"still-not-an-email", "not-an-email"} {
		m := want(t, e.Do(&e.Super, http.MethodPatch, path, map[string]any{"email": email}), http.StatusBadRequest)
		if _, ok := m["email"]; !ok {
			t.Errorf("PATCH email %q = %v", email, m)
		}
	}
}

// TestUsernameNormalization：帳號以 NFKC 正規化後驗證與寫入（#31）。
func TestUsernameNormalization(t *testing.T) {
	e := apitest.New(t)
	users := v2 + "users/"
	m := want(t, e.Do(&e.Super, http.MethodPost, users, map[string]any{"username": "ｎｅｗ１", "password": "pw"}), http.StatusCreated)
	if m["username"] != "new1" {
		t.Errorf("POST ｎｅｗ１ = %v", m["username"])
	}
	// 正規化之後才超過長度上限（ﬃ 展開成 3 個字元）。
	m = want(t, e.Do(&e.Super, http.MethodPost, users, map[string]any{"username": strings.Repeat("ﬃ", 60), "password": "pw"}), http.StatusBadRequest)
	if !reflect.DeepEqual(m["username"], []any{"Ensure this field has no more than 150 characters."}) {
		t.Errorf("POST ﬃ×60 = %v", m)
	}
	// 正規化之後與既有的帳號相同。
	m = want(t, e.Do(&e.Super, http.MethodPatch, users+id(e.MemberA.ID)+"/", map[string]any{"username": "ａｄｍｉｎＡ"}), http.StatusBadRequest)
	if !reflect.DeepEqual(m["username"], []any{"A user with that username already exists."}) {
		t.Errorf("PATCH ａｄｍｉｎＡ = %v", m)
	}
	// 非管理者送出全形、正規化後等於自己的帳號：AWX 的 update_filter 以請求的原始值比較，403。
	m = want(t, e.Do(&e.MemberA, http.MethodPatch, users+id(e.MemberA.ID)+"/", map[string]any{"username": "ｍｅｍｂｅｒＡ"}), http.StatusForbidden)
	if m["detail"] != "Cannot change username." {
		t.Errorf("PATCH self ｍｅｍｂｅｒＡ = %v", m)
	}
}

// TestUsernameTakenWithOtherErrors：帳號已被使用時，與其他欄位錯誤一起回傳（AWX 的 UniqueValidator，#87）；
// 不能建立成員的 actor 不查詢，帳號存在與否的回應相同（ADR 0038）。
func TestUsernameTakenWithOtherErrors(t *testing.T) {
	e := apitest.New(t)
	taken := []any{"A user with that username already exists."}
	check := func(name string, m map[string]any, fields ...string) {
		t.Helper()
		if !reflect.DeepEqual(m["username"], taken) {
			t.Errorf("%s: username = %v", name, m["username"])
		}
		for _, f := range fields {
			if _, ok := m[f]; !ok {
				t.Errorf("%s: no %s error in %v", name, f, m)
			}
		}
	}
	check("POST users/", want(t, e.Do(&e.Super, http.MethodPost, v2+"users/", map[string]any{"username": "adminA", "email": "bad"}), http.StatusBadRequest), "email", "password")
	user := v2 + "users/" + id(e.MemberA.ID) + "/"
	check("PATCH", want(t, e.Do(&e.Super, http.MethodPatch, user, map[string]any{"username": "adminA", "email": "bad"}), http.StatusBadRequest), "email")
	// 送出自己原本的帳號不算重複。
	want(t, e.Do(&e.Super, http.MethodPatch, user, map[string]any{"username": "memberA"}), http.StatusOK)
	members := v2 + "organizations/" + id(e.OrgA.ID) + "/users/"
	check("POST members", want(t, e.Do(&e.AdminA, http.MethodPost, members, map[string]any{"username": "memberA", "email": "bad", "password": "pw"}), http.StatusBadRequest), "email")

	// memberA 不能建立成員：帳號存在與否都是 403，欄位錯誤時都只有欄位本身的錯誤。
	for _, name := range []string{"adminA", "brand-new"} {
		want(t, e.Do(&e.MemberA, http.MethodPost, members, map[string]any{"username": name, "password": "pw"}), http.StatusForbidden)
		m := want(t, e.Do(&e.MemberA, http.MethodPost, members, map[string]any{"username": name, "email": "bad", "password": "pw"}), http.StatusBadRequest)
		if _, ok := m["username"]; ok {
			t.Errorf("memberA POST %s: username error %v", name, m)
		}
	}
}
