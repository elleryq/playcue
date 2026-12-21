package activityapi_test

import (
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

const (
	v2 = "/api/v2/"
	gw = "/api/gateway/v1/"
)

// list 回傳列表的結果。測試的紀錄很少，列表先篩選再排序（query.Schema.FilterFirst）；同時以 count_disabled
// 查詢（不知道筆數，直接排序），確認兩種查詢的結果相同。
func (f *fixture) list(u identity.User, path string) []obj {
	f.T.Helper()
	get := func(path string) []obj {
		rec := f.Do(&u, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			f.T.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
		}
		m := apitest.Want(f.T, rec, http.StatusOK)
		out := []obj{}
		for _, r := range m["results"].([]any) {
			out = append(out, r.(obj))
		}
		return out
	}
	out := get(path)
	// count_disabled 只有第一頁：第 p 頁（每頁 k 筆）與每頁 k×p 筆的最後 k 筆比較。
	base, params, _ := strings.Cut(path, "?")
	v, err := url.ParseQuery(params)
	if err != nil {
		f.T.Fatal(err)
	}
	page, size := 1, 25
	if p := v.Get("page"); p != "" {
		page, _ = strconv.Atoi(p)
	}
	if k := v.Get("page_size"); k != "" {
		size, _ = strconv.Atoi(k)
	}
	v.Del("page")
	v.Set("page_size", strconv.Itoa(size*page))
	v.Set("count_disabled", "1")
	other := get(base + "?" + v.Encode())
	other = other[min(len(other), size*(page-1)):]
	if !reflect.DeepEqual(other, out) {
		f.T.Errorf("%s with count_disabled = %v\nwant %v", path, other, out)
	}
	return out
}

// last 以 superuser 取得 API 的最後一筆紀錄的詳細頁。
func (f *fixture) last(prefix string) obj {
	f.T.Helper()
	path := prefix + "activity_stream/"
	if prefix == gw {
		path = prefix + "activitystream/"
	}
	return apitest.Want(f.T, f.Do(&f.Super, http.MethodGet, path+apitest.ID(f.maxID())+"/", nil), http.StatusOK)
}

func (f *fixture) do(method, path string, body any) obj {
	f.T.Helper()
	rec := f.Do(&f.Super, method, path, body)
	if rec.Code >= 300 {
		f.T.Fatalf("%s %s = %d %s", method, path, rec.Code, rec.Body)
	}
	if rec.Body.Len() == 0 {
		return nil
	}
	return apitest.Want(f.T, rec, rec.Code)
}

func wantJSON(t *testing.T, what string, got any, want string) {
	t.Helper()
	if g := string(apitest.MustJSON(t, got)); g != want {
		t.Errorf("%s = %s\nwant %s", what, g, want)
	}
}

// 兩套 API 的表示：欄位與順序、changes 的格式、敏感欄位、指派角色。
func TestRepresentation(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	super, orgA := apitest.ID(f.Super.ID), apitest.ID(f.OrgA.ID)

	created := f.do("POST", v2+"users/", obj{"username": "bob", "password": "hunter2-secret", "email": "bob@example.com"})
	bob := apitest.ID(int64(created["id"].(float64)))
	id := apitest.ID(f.maxID())
	rec := f.Do(&f.Super, http.MethodGet, v2+"activity_stream/"+id+"/", nil)
	wantKeys := []string{
		"id", "type", "url", "related", "summary_fields", "timestamp", "operation", "changes",
		"object1", "object2", "object_association", "action_node", "object_type",
	}
	if got := apitest.Keys(t, rec.Body.Bytes()); !slices.Equal(got, wantKeys) {
		t.Errorf("controller keys = %v", got)
	}
	m := apitest.Want(t, rec, http.StatusOK)
	wantJSON(t, "changes", m["changes"], `{"email":"bob@example.com","first_name":"","is_superuser":false,"last_name":"","password":"hidden","username":"bob"}`)
	wantJSON(t, "related", m["related"], `{"actor":"/api/v2/users/`+super+`/","user":["/api/v2/users/`+bob+`/"]}`)
	wantJSON(t, "summary_fields", m["summary_fields"], `{"actor":{"first_name":"","id":`+super+`,"last_name":"","username":"super"},"user":[{"id":`+bob+`,"username":"bob"}]}`)
	if m["object1"] != "user" || m["object2"] != "" || m["object_association"] != "" || m["object_type"] != "" || m["action_node"] != "n" || m["type"] != "activity_stream" {
		t.Errorf("controller entry = %v", m)
	}

	rec = f.Do(&f.Super, http.MethodGet, gw+"activitystream/"+id+"/", nil)
	wantKeys = []string{
		"id", "url", "related", "summary_fields", "created", "created_by", "operation", "changes", "content_type", "object_id",
		"related_content_type", "related_object_id", "content_type_model", "related_content_type_model",
	}
	if got := apitest.Keys(t, rec.Body.Bytes()); !slices.Equal(got, wantKeys) {
		t.Errorf("gateway keys = %v", got)
	}
	m = apitest.Want(t, rec, http.StatusOK)
	wantJSON(t, "changes", m["changes"], `{"added_fields":{"email":"bob@example.com","first_name":"","is_superuser":false,"last_name":"","password":"$encrypted$","username":"bob"},"changed_fields":{},"removed_fields":{}}`)
	wantJSON(t, "related", m["related"], `{"content_object":"`+gw+`users/`+bob+`/","created_by":"`+gw+`users/`+super+`/"}`)
	if m["content_type"] != "shared.user" || m["content_type_model"] != "user" || m["object_id"] != bob || m["related_content_type"] != nil || m["created_by"] != float64(f.Super.ID) {
		t.Errorf("gateway entry = %v", m)
	}
	// 列表沒有 content_object。
	item := f.list(f.Super, gw+"activitystream/?page_size=1")[0]
	if item["id"] != m["id"] || item["related"].(obj)["content_object"] != nil || item["summary_fields"].(obj)["content_object"] != nil {
		t.Errorf("gateway list item = %v", item)
	}

	// 一個請求同時修改欄位與密碼只有一筆紀錄。
	f.do("PATCH", v2+"users/"+bob+"/", obj{"first_name": "Bob", "is_superuser": true, "password": "another-secret"})
	wantJSON(t, "update", f.last(v2)["changes"], `{"first_name":["","Bob"],"is_superuser":[false,true],"password":["hidden","hidden"]}`)
	wantJSON(t, "update", f.last(gw)["changes"], `{"added_fields":{},"changed_fields":{"first_name":["","Bob"],"is_superuser":[false,true],"password":["$encrypted$","$encrypted$"]},"removed_fields":{}}`)

	// 指派角色。
	f.do("POST", v2+"organizations/"+orgA+"/users/", obj{"id": created["id"]})
	role := apitest.ID(f.role(rbac.OrganizationMember))
	m = f.last(v2)
	wantJSON(t, "associate", m["changes"], `{"action":"associate","object1":"user","object1_pk":`+bob+`,"object2":"organization","object2_pk":`+orgA+`,"relationship":"Organization Member"}`)
	if m["operation"] != "associate" || m["object1"] != "user" || m["object2"] != "organization" || m["object_association"] != "role" || m["object_type"] != "organization" {
		t.Errorf("associate = %v", m)
	}
	wantJSON(t, "associate related", m["related"], `{"actor":"/api/v2/users/`+super+`/","organization":["/api/v2/organizations/`+orgA+`/"],"role":["/api/v2/role_definitions/`+role+`/"],"user":["/api/v2/users/`+bob+`/"]}`)
	m = f.last(gw)
	if m["changes"] != nil || m["related_content_type"] != "shared.organization" || m["related_object_id"] != orgA || m["related_content_type_model"] != "organization" {
		t.Errorf("gateway associate = %v", m)
	}
	wantJSON(t, "gateway associate role", m["summary_fields"].(obj)["role_definition"], `{"id":`+role+`,"name":"Organization Member"}`)

	// 全域角色的關聯物件是角色本身。
	f.do("PATCH", v2+"users/"+bob+"/", obj{"is_system_auditor": true})
	if m = f.last(v2); m["object2"] != "role_definition" || m["object_type"] != "" || m["operation"] != "associate" {
		t.Errorf("auditor = %v", m)
	}

	// token 的值不在紀錄中，只有說明與 scope 等。
	token := f.do("POST", v2+"tokens/", obj{"description": "ci"})
	m = f.last(v2)
	if c := m["changes"].(obj); m["object1"] != "o_auth2_access_token" || len(c) != 4 || c["description"] != "ci" || c["scope"] != "write" || c["user"] != float64(f.Super.ID) || c["expires"] == nil {
		t.Errorf("token = %v", m)
	}
	if m = f.last(gw); m["content_type"] != "shared.oauth2accesstoken" || m["content_type_model"] != "oauth2accesstoken" {
		t.Errorf("gateway token = %v", m)
	}

	// 密碼、雜湊與 token 的值都不在資料表中。
	var all string
	if err := f.Pool.QueryRow(t.Context(), "SELECT string_agg(a::text, '|') FROM activity_stream a").Scan(&all); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"hunter2-secret", "another-secret", "argon2", token["token"].(string), auth.TokenPrefix, apitest.Password} {
		if strings.Contains(all, secret) {
			t.Errorf("activity_stream contains %q", secret)
		}
	}
}

// 物件與操作者刪除之後，摘要使用當時的名稱，related 只列出還存在的物件。
func TestDeletedObjects(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	boss := f.User("boss", true)
	tm := f.Team("ops", f.OrgA)
	if rec := f.Do(&boss, "PATCH", v2+"teams/"+apitest.ID(tm.ID)+"/", obj{"name": "ops2"}); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	path := "activity_stream/" + apitest.ID(f.maxID()) + "/"
	gpath := "activitystream/" + apitest.ID(f.maxID()) + "/"
	f.do("PATCH", v2+"teams/"+apitest.ID(tm.ID)+"/", obj{"name": "ops3"})
	f.do("DELETE", v2+"teams/"+apitest.ID(tm.ID)+"/", nil)
	wantJSON(t, "delete", f.last(v2)["changes"], `{"description":"","name":"ops3","organization":`+apitest.ID(f.OrgA.ID)+`}`)
	wantJSON(t, "delete", f.last(gw)["changes"], `{"added_fields":{},"changed_fields":{},"removed_fields":{"description":"","name":"ops3","organization":`+apitest.ID(f.OrgA.ID)+`}}`)
	f.do("DELETE", v2+"users/"+apitest.ID(boss.ID)+"/", nil)

	m := f.do("GET", v2+path, nil)
	wantJSON(t, "related", m["related"], `{}`)
	wantJSON(t, "summary_fields", m["summary_fields"], `{"actor":{"first_name":"","id":null,"last_name":"","username":"boss"},"team":[{"id":`+apitest.ID(tm.ID)+`,"name":"ops2"}]}`)
	m = f.do("GET", gw+gpath, nil)
	wantJSON(t, "related", m["related"], `{}`)
	if m["created_by"] != nil || m["object_id"] != apitest.ID(tm.ID) {
		t.Errorf("gateway = %v", m)
	}
	wantJSON(t, "summary_fields", m["summary_fields"], `{"content_object":{"id":`+apitest.ID(tm.ID)+`,"name":"ops2"},"created_by":{"first_name":"","id":null,"last_name":"","username":"boss"}}`)

	// 系統的紀錄沒有操作者。
	first := f.list(f.Super, v2+"activity_stream/?page_size=1")[0]
	if first["summary_fields"].(obj)["actor"] != nil || first["related"].(obj)["actor"] != nil {
		t.Errorf("system entry = %v", first)
	}
}

// 可見範圍（ADR 0033）。每筆紀錄以 "<操作> <物件>" 表示。
func TestVisibility(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	adminB := f.User("adminB", false)
	f.Assign(rbac.OrganizationAdmin, adminB, &f.OrgB.ID)
	f.Assign(rbac.OrganizationMember, f.MemberA, &f.OrgB.ID) // MemberA 同時屬於 A 與 B
	teamA, teamB := f.Team("teamA", f.OrgA), f.Team("teamB", f.OrgB)
	memberA := apitest.ID(f.MemberA.ID)

	for _, c := range []struct {
		name         string
		method, path string
		body         any
		// 除了 superuser 與 Auditor 以外，哪些人看得到最後一筆紀錄。
		want []string
	}{
		{"user update", "PATCH", "users/" + memberA + "/", obj{"first_name": "M"}, []string{"adminA", "adminB", "memberA"}},
		{"outsider update", "PATCH", "users/" + apitest.ID(f.Outsider.ID) + "/", obj{"first_name": "O"}, []string{"outsider"}},
		{"org update", "PATCH", "organizations/" + apitest.ID(f.OrgA.ID) + "/", obj{"description": "d"}, []string{"adminA"}},
		{"team A update", "PATCH", "teams/" + apitest.ID(teamA.ID) + "/", obj{"description": "d"}, []string{"adminA", "memberA"}},
		{"team B update", "PATCH", "teams/" + apitest.ID(teamB.ID) + "/", obj{"description": "d"}, []string{"adminB", "memberA"}},
		// A 的管理者看不到使用者在 B 的角色指派。
		{"role in B", "POST", "teams/" + apitest.ID(teamB.ID) + "/users/", obj{"id": f.MemberA.ID}, []string{"adminB", "memberA"}},
		{"outsider in team A", "POST", "teams/" + apitest.ID(teamA.ID) + "/users/", obj{"id": f.Outsider.ID}, []string{"adminA", "memberA", "outsider"}},
		// 組織上的指派只有組織的管理者與本人看得到。
		{"member of A", "POST", "organizations/" + apitest.ID(f.OrgA.ID) + "/admins/", obj{"id": f.Auditor.ID}, []string{"adminA"}},
		{"global role", "POST", "role_user_assignments/", obj{"role_definition": f.role(rbac.PlatformAuditor), "user": f.Super.ID}, nil},
		{"role definition", "POST", "role_definitions/", obj{"name": "r", "content_type": "shared.organization", "permissions": []string{"shared.view_organization"}}, nil},
		{"token", "POST", "tokens/", obj{}, nil},
		{"team move", "PATCH", "teams/" + apitest.ID(teamB.ID) + "/", obj{"organization": f.OrgA.ID}, []string{"adminA", "adminB", "memberA"}},
		// 刪除的團隊：組織的管理者仍看得到，成員看不到。
		{"team delete", "DELETE", "teams/" + apitest.ID(teamB.ID) + "/", nil, []string{"adminA"}},
		// 刪除的使用者：看紀錄當時所屬的組織。
		{"user delete", "DELETE", "users/" + memberA + "/", nil, []string{"adminA", "adminB"}},
		{"org delete", "DELETE", "organizations/" + apitest.ID(f.OrgB.ID) + "/", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.T = t
			f.do(c.method, v2+c.path, c.body)
			id := apitest.ID(f.maxID())
			for _, u := range []identity.User{f.Super, f.Auditor, f.AdminA, adminB, f.MemberA, f.Outsider} {
				want := u.ID == f.Super.ID || u.ID == f.Auditor.ID || slices.Contains(c.want, u.Username)
				if c.name == "user delete" && u.ID == f.MemberA.ID || c.name == "org delete" && u.ID == f.MemberA.ID {
					continue // 已經刪除
				}
				for _, path := range []string{v2 + "activity_stream/", gw + "activitystream/"} {
					if got := len(f.list(u, path+"?id="+id)) == 1; got != want {
						t.Errorf("%s in %s list = %v, want %v", u.Username, path, got, want)
					}
					status := http.StatusNotFound
					if want {
						status = http.StatusOK
					}
					if rec := f.Do(&u, http.MethodGet, path+id+"/", nil); rec.Code != status {
						t.Errorf("%s GET %s = %d, want %d", u.Username, path, rec.Code, status)
					}
				}
			}
		})
	}
}

// 別人的 token、登入與登出只有本人、superuser 與 Platform Auditor 看得到；由 superuser 撤銷時擁有者也看得到。
func TestOwnEntries(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	id, _, err := auth.NewTokens(f.Pool, f.Settings).Create(t.Context(), &auth.Identity{User: f.MemberA}, auth.ScopeRead, "")
	if err != nil {
		t.Fatal(err)
	}
	f.do("DELETE", v2+"tokens/"+apitest.ID(id)+"/", nil)
	if rec := f.Do(nil, http.MethodPost, "/api/login/", obj{"username": "memberA", "password": apitest.Password}); rec.Code != http.StatusFound {
		t.Fatalf("login = %d", rec.Code)
	}
	for _, c := range []struct {
		u    identity.User
		want int
	}{{f.Super, 3}, {f.Auditor, 3}, {f.MemberA, 3}, {f.AdminA, 0}, {f.Outsider, 0}} {
		if got := len(f.list(c.u, v2+"activity_stream/?or__object1=o_auth2_access_token&or__object1=session")); got != c.want {
			t.Errorf("%s sees %d token and session entries, want %d", c.u.Username, got, c.want)
		}
	}
	if rec := f.Do(nil, http.MethodGet, v2+"activity_stream/", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous = %d", rec.Code)
	}
	for _, path := range []string{v2 + "activity_stream/", gw + "activitystream/"} {
		if rec := f.Do(&f.Super, http.MethodPost, path, obj{}); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d", path, rec.Code)
		}
		if rec := f.Do(&f.Super, http.MethodDelete, path+"1/", nil); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("DELETE %s = %d", path, rec.Code)
		}
	}
}

func TestFilters(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	tm := f.Team("ops", f.OrgA)
	team := apitest.ID(tm.ID)
	f.do("PATCH", v2+"teams/"+team+"/", obj{"description": "needle"})
	f.do("POST", v2+"teams/"+team+"/users/", obj{"id": f.MemberA.ID})
	ops := func(path string) []string {
		t.Helper()
		out := []string{}
		for _, r := range f.list(f.Super, path) {
			out = append(out, r["operation"].(string))
		}
		return out
	}
	teamPath := "content_type=shared.team&object_id=" + team
	for path, want := range map[string][]string{
		v2 + "activity_stream/?team=" + team:                                              {"create", "update", "associate"}, // 由舊到新
		v2 + "activity_stream/?team__name=ops&operation=update":                           {"update"},
		v2 + "activity_stream/?user=" + apitest.ID(f.MemberA.ID) + "&object2=team":        {"associate"},
		v2 + "activity_stream/?user=" + apitest.ID(f.MemberA.ID) + "&not__team=" + team:   {"create", "associate"},
		v2 + "activity_stream/?team__in=" + team + ",999999":                              {"create", "update", "associate"},
		v2 + "activity_stream/?team__isnull=false":                                        {"create", "update", "associate"},
		v2 + "activity_stream/?user=" + apitest.ID(f.MemberA.ID) + "&team__isnull=true":   {"create", "associate"},
		v2 + "activity_stream/?user=" + apitest.ID(f.MemberA.ID) + "&not__team__name=ops": {"create", "associate"},
		v2 + "activity_stream/?search=needle":                                             {"update"},
		v2 + "activity_stream/?actor=" + apitest.ID(f.Super.ID):                           {"update", "associate"},
		v2 + "activity_stream/?actor__username=super&order_by=-id":                        {"associate", "update"},
		v2 + "activity_stream/?actor__isnull=true&object1=team":                           {"create"},
		v2 + "activity_stream/?team=" + team + "&not__actor__username=super":              {"create"}, // 包含系統
		v2 + "activity_stream/?team=" + team + "&actor__username__isnull=true":            {"create"},
		v2 + "activity_stream/?team=" + team + "&actor__username__in=super,x":             {"update", "associate"},
		v2 + "activity_stream/?timestamp__lt=2000-01-01T00:00:00Z":                        {},
		v2 + "teams/" + team + "/activity_stream/":                                        {"create", "update", "associate"},
		v2 + "users/" + apitest.ID(f.Super.ID) + "/activity_stream/":                      {"create", "update", "associate"}, // 操作者也算
		v2 + "users/" + apitest.ID(f.MemberA.ID) + "/activity_stream/":                    {"create", "associate", "associate"},
		v2 + "organizations/" + apitest.ID(f.OrgB.ID) + "/activity_stream/":               {"create"},
		gw + "activitystream/?" + teamPath:                                                {"update", "create"}, // 由新到舊
		gw + "activitystream/?related_content_type=shared.team":                           {"associate"},
		gw + "activitystream/?created_by__username=super&operation=update":                {"update"},
		gw + "activitystream/?not__created_by__username=super&" + teamPath:                {"create"},
		gw + "activitystream/?created__gt=2000-01-01T00:00:00Z&search=needle":             {"update"},
	} {
		if got := ops(path); !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	// 排序與分頁：f.list 比對先篩選再排序與直接排序的結果。
	for _, path := range []string{
		v2 + "activity_stream/?order_by=actor__username&page_size=1&page=2",
		v2 + "activity_stream/?order_by=-actor__username,-timestamp&page_size=2&page=2",
		v2 + "activity_stream/?or__team=" + team + "&or__operation=create&order_by=-id&page_size=2&page=2",
		gw + "activitystream/?order_by=created_by__username",
		gw + "activitystream/?order_by=-created&page_size=1&page=3",
	} {
		if len(f.list(f.Super, path)) == 0 {
			t.Errorf("%s is empty", path)
		}
	}
	for _, path := range []string{
		v2 + "activity_stream/?actor__email=x", v2 + "activity_stream/?changes__added_fields__name=ops",
		gw + "activitystream/?created_by__email__startswith=a", gw + "activitystream/?changes__added_fields__name=ops",
		gw + "activitystream/?object_id=x",
	} {
		if rec := f.Do(&f.Super, http.MethodGet, path, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d", path, rec.Code)
		}
	}
	// 子端點同樣套用可見範圍；看不到父物件時 404。
	if got := f.list(f.MemberA, v2+"organizations/"+apitest.ID(f.OrgA.ID)+"/activity_stream/"); len(got) != 1 || got[0]["operation"] != "associate" {
		t.Errorf("member sees %v", got)
	}
	if rec := f.Do(&f.Outsider, http.MethodGet, v2+"teams/"+team+"/activity_stream/", nil); rec.Code != http.StatusNotFound {
		t.Errorf("outsider = %d", rec.Code)
	}

	// 物件的 related 連到自己的紀錄。
	for _, p := range []string{"users/" + apitest.ID(f.MemberA.ID), "organizations/" + apitest.ID(f.OrgA.ID), "teams/" + team} {
		for _, prefix := range []string{v2, gw} {
			link, _ := f.do("GET", prefix+p+"/", nil)["related"].(obj)["activity_stream"].(string)
			if link == "" || len(f.list(f.Super, link)) == 0 {
				t.Errorf("%s%s related.activity_stream = %q", prefix, p, link)
			}
		}
	}

	// OPTIONS。
	m := f.do("OPTIONS", v2+"activity_stream/", nil)
	if m["name"] != "Activity Stream List" || !reflect.DeepEqual(m["search_fields"], []any{"changes"}) || m["actions"].(obj)["GET"].(obj)["operation"].(obj)["type"] != "choice" {
		t.Errorf("OPTIONS = %v", m)
	}
	if m = f.do("OPTIONS", gw+"activitystream/", nil); m["name"] != "Activity Stream Entries" || m["actions"] != nil {
		t.Errorf("gateway OPTIONS = %v", m)
	}
}
