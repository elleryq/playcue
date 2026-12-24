package gateway_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/store"
)

// 共用的測試環境（apitest）。
type env = apitest.Env

const pw = apitest.Password

func newEnv(t *testing.T) *env { return apitest.New(t) }

var (
	want     = apitest.Want
	names    = apitest.Names
	keys     = apitest.Keys
	id       = apitest.ID
	mustJSON = apitest.MustJSON
)

const v1 = "/api/gateway/v1/"

func TestRoot(t *testing.T) {
	e := newEnv(t)
	m := want(t, e.Do(nil, http.MethodGet, v1, nil), http.StatusOK)
	if m["users"] != v1+"users/" || m["session"] != v1+"session/" {
		t.Errorf("root = %v", m)
	}
	rec := e.Do(nil, http.MethodGet, v1+"users/", nil)
	want(t, rec, http.StatusUnauthorized)
	if got := rec.Header().Get("WWW-Authenticate"); got != "Session" {
		t.Errorf("WWW-Authenticate = %q", got)
	}
}

func TestOrganizations(t *testing.T) {
	e := newEnv(t)
	e.Org("C")

	// 可見範圍。
	m := want(t, e.Do(&e.MemberA, http.MethodGet, v1+"organizations/", nil), http.StatusOK)
	if got := names(t, m, "name"); !reflect.DeepEqual(got, []string{"A"}) {
		t.Errorf("member sees %v", got)
	}
	m = want(t, e.Do(&e.Auditor, http.MethodGet, v1+"organizations/", nil), http.StatusOK)
	if m["count"].(float64) != 3 {
		t.Errorf("auditor count = %v", m["count"])
	}
	want(t, e.Do(&e.MemberA, http.MethodGet, v1+"organizations/"+id(e.OrgB.ID)+"/", nil), http.StatusNotFound)
	want(t, e.Do(&e.MemberA, http.MethodGet, v1+"organizations/A/", nil), http.StatusOK)

	// 建立：只有全域的 add_organization（superuser）。
	want(t, e.Do(&e.AdminA, http.MethodPost, v1+"organizations/", map[string]any{"name": "D"}), http.StatusForbidden)
	rec := e.Do(&e.Super, http.MethodPost, v1+"organizations/", map[string]any{"name": "D", "description": "d"})
	m = want(t, rec, http.StatusCreated)
	wantKeys := []string{"id", "url", "related", "summary_fields", "created", "created_by", "modified", "modified_by", "name", "description", "managed"}
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("keys = %v", got)
	}
	newID := int64(m["id"].(float64))
	if rec.Header().Get("Location") != v1+"organizations/"+id(newID)+"/" || m["created_by"].(float64) != float64(e.Super.ID) {
		t.Errorf("created = %v, Location = %q", m, rec.Header().Get("Location"))
	}
	sf := m["summary_fields"].(map[string]any)
	if sf["created_by"].(map[string]any)["username"] != "super" {
		t.Errorf("summary_fields = %v", sf)
	}
	related := m["related"].(map[string]any)
	if related["teams"] != v1+"organizations/"+id(newID)+"/teams/" || related["created_by"] != v1+"users/"+id(e.Super.ID)+"/" {
		t.Errorf("related = %v", related)
	}
	m = want(t, e.Do(&e.Super, http.MethodPost, v1+"organizations/", map[string]any{"name": "D"}), http.StatusBadRequest)
	if m["name"] == nil {
		t.Errorf("duplicate name = %v", m)
	}

	// 修改與刪除：看得到但沒有權限時 403，看不到時 404。
	a := v1 + "organizations/" + id(e.OrgA.ID) + "/"
	want(t, e.Do(&e.MemberA, http.MethodPatch, a, map[string]any{"description": "x"}), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodPatch, v1+"organizations/"+id(e.OrgB.ID)+"/", map[string]any{"description": "x"}), http.StatusNotFound)
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, a, map[string]any{"description": "x"}), http.StatusOK)
	if m["description"] != "x" || m["name"] != "A" || m["modified_by"].(float64) != float64(e.AdminA.ID) {
		t.Errorf("patched = %v", m)
	}
	want(t, e.Do(&e.AdminA, http.MethodPut, a, map[string]any{"description": "y"}), http.StatusBadRequest)
	want(t, e.Do(&e.MemberA, http.MethodDelete, a, nil), http.StatusForbidden)
	want(t, e.Do(&e.Super, http.MethodDelete, v1+"organizations/"+id(newID)+"/", nil), http.StatusNoContent)
}

func TestOptions(t *testing.T) {
	e := newEnv(t)
	rec := e.Do(&e.Super, http.MethodOptions, v1+"organizations/", nil)
	m := want(t, rec, http.StatusOK)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{"name", "description", "renders", "parses", "actions"}) {
		t.Errorf("metadata keys = %v", got)
	}
	actions := m["actions"].(map[string]any)
	if _, ok := actions["GET"]; ok || actions["POST"] == nil {
		t.Fatalf("actions = %v", actions)
	}
	var raw struct {
		Actions struct {
			POST json.RawMessage `json:"POST"`
		} `json:"actions"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if got := keys(t, raw.Actions.POST); got[0] != "id" || got[8] != "name" {
		t.Errorf("POST fields = %v", got)
	}
	name := actions["POST"].(map[string]any)["name"].(map[string]any)
	if got := keys(t, mustJSON(t, name)); len(got) == 0 || name["type"] != "string" || name["required"] != true || name["max_length"].(float64) != 512 {
		t.Errorf("name = %v", name)
	}
	id0 := actions["POST"].(map[string]any)["id"].(map[string]any)
	if id0["read_only"] != true || id0["required"] != false {
		t.Errorf("id = %v", id0)
	}

	// 沒有權限時不列出 actions。
	m = want(t, e.Do(&e.MemberA, http.MethodOptions, v1+"organizations/", nil), http.StatusOK)
	if m["actions"] != nil {
		t.Errorf("member actions = %v", m["actions"])
	}
	a := v1 + "organizations/" + id(e.OrgA.ID) + "/"
	m = want(t, e.Do(&e.AdminA, http.MethodOptions, a, nil), http.StatusOK)
	if m["actions"].(map[string]any)["PUT"] == nil {
		t.Errorf("admin detail actions = %v", m["actions"])
	}
	m = want(t, e.Do(&e.MemberA, http.MethodOptions, a, nil), http.StatusOK)
	if m["actions"] != nil {
		t.Errorf("member detail actions = %v", m["actions"])
	}
	// 子列表也是 DRF 的 SimpleMetadata，沒有 AWX 的 types 等欄位（ADR 0026）。
	rec = e.Do(&e.Super, http.MethodOptions, v1+"organizations/"+id(e.OrgA.ID)+"/teams/", nil)
	want(t, rec, http.StatusOK)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{"name", "description", "renders", "parses"}) {
		t.Errorf("sublist metadata keys = %v", got)
	}
	// 團隊：在任一個組織有 add_team 就列出 POST。
	m = want(t, e.Do(&e.AdminA, http.MethodOptions, v1+"teams/", nil), http.StatusOK)
	if m["actions"].(map[string]any)["POST"] == nil {
		t.Errorf("team actions = %v", m["actions"])
	}
	m = want(t, e.Do(&e.AdminA, http.MethodOptions, v1+"users/", nil), http.StatusOK)
	pwField := m["actions"].(map[string]any)["POST"].(map[string]any)["password"].(map[string]any)
	if pwField["type"] != "string" || pwField["read_only"] != false {
		t.Errorf("password = %v", pwField)
	}
}

func TestTeams(t *testing.T) {
	e := newEnv(t)
	e.Team("B1", e.OrgB)

	m := want(t, e.Do(&e.MemberA, http.MethodGet, v1+"teams/", nil), http.StatusOK)
	if m["count"].(float64) != 0 {
		t.Errorf("member sees %v", m["results"])
	}

	// 在自己管理的組織建立團隊。
	rec := e.Do(&e.AdminA, http.MethodPost, v1+"teams/", map[string]any{"name": "A1", "organization": e.OrgA.ID})
	m = want(t, rec, http.StatusCreated)
	wantKeys := []string{"id", "url", "related", "summary_fields", "created", "created_by", "modified", "modified_by", "name", "organization", "description"}
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("keys = %v", got)
	}
	sf := m["summary_fields"].(map[string]any)
	if o := sf["organization"].(map[string]any); o["name"] != "A" {
		t.Errorf("summary organization = %v", o)
	}
	if m["related"].(map[string]any)["organization"] != v1+"organizations/"+id(e.OrgA.ID)+"/" {
		t.Errorf("related = %v", m["related"])
	}
	a1 := int64(m["id"].(float64))

	// 其他組織：403 與欄位訊息；組織不存在：400。
	m = want(t, e.Do(&e.AdminA, http.MethodPost, v1+"teams/", map[string]any{"name": "X", "organization": e.OrgB.ID}), http.StatusForbidden)
	if !reflect.DeepEqual(m, map[string]any{"organization": []any{"You do not have permission to use this object."}}) {
		t.Errorf("forbidden body = %v", m)
	}
	m = want(t, e.Do(&e.AdminA, http.MethodPost, v1+"teams/", map[string]any{"name": "X", "organization": 999999}), http.StatusBadRequest)
	if m["organization"] == nil {
		t.Errorf("invalid pk body = %v", m)
	}
	want(t, e.Do(&e.AdminA, http.MethodPost, v1+"teams/", map[string]any{"name": "A1", "organization": e.OrgA.ID}), http.StatusBadRequest)

	// named URL、組織的團隊列表。
	m = want(t, e.Do(&e.MemberA, http.MethodGet, v1+"teams/A1++A/", nil), http.StatusOK)
	if int64(m["id"].(float64)) != a1 {
		t.Errorf("named url = %v", m)
	}
	m = want(t, e.Do(&e.AdminA, http.MethodGet, v1+"organizations/"+id(e.OrgA.ID)+"/teams/", nil), http.StatusOK)
	if got := names(t, m, "name"); !reflect.DeepEqual(got, []string{"A1"}) {
		t.Errorf("org teams = %v", got)
	}

	// 移到沒有 add_team 的組織：403；組織成員不能修改。
	path := v1 + "teams/" + id(a1) + "/"
	want(t, e.Do(&e.AdminA, http.MethodPatch, path, map[string]any{"organization": e.OrgB.ID}), http.StatusForbidden)
	want(t, e.Do(&e.MemberA, http.MethodPatch, path, map[string]any{"description": "x"}), http.StatusForbidden)
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, path, map[string]any{"description": "x"}), http.StatusOK)
	if m["description"] != "x" {
		t.Errorf("patched = %v", m)
	}
	want(t, e.Do(&e.Super, http.MethodPatch, path, map[string]any{"organization": e.OrgB.ID}), http.StatusOK)
	// 組織管理者看得到所有團隊（ORG_ADMINS_CAN_SEE_ALL_USERS），但不能刪除其他組織的團隊。
	want(t, e.Do(&e.AdminA, http.MethodDelete, path, nil), http.StatusForbidden)
	want(t, e.Do(&e.MemberA, http.MethodDelete, path, nil), http.StatusNotFound)
	want(t, e.Do(&e.Super, http.MethodDelete, path, nil), http.StatusNoContent)
}

// MANAGE_ORGANIZATION_AUTH 為 false 時，只有 superuser 能寫入團隊，與 controller API 相同（ADR 0028）。
func TestTeamsManageOrganizationAuth(t *testing.T) {
	e := newEnv(t)
	path := v1 + "teams/" + id(e.Team("T", e.OrgA).ID) + "/"
	e.Setting("MANAGE_ORGANIZATION_AUTH", false)
	body := map[string]any{"name": "x", "organization": e.OrgA.ID}

	want(t, e.Do(&e.AdminA, http.MethodPost, v1+"teams/", body), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodPatch, path, map[string]any{"description": "x"}), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodDelete, path, nil), http.StatusForbidden)
	for _, p := range []string{v1 + "teams/", path} {
		if m := want(t, e.Do(&e.AdminA, http.MethodOptions, p, nil), http.StatusOK); m["actions"] != nil {
			t.Errorf("%s actions = %v", p, m["actions"])
		}
	}
	want(t, e.Do(&e.Super, http.MethodPost, v1+"teams/", body), http.StatusCreated)
	want(t, e.Do(&e.Super, http.MethodPatch, path, map[string]any{"description": "x"}), http.StatusOK)
	want(t, e.Do(&e.Super, http.MethodDelete, path, nil), http.StatusNoContent)
}

func TestUsers(t *testing.T) {
	e := newEnv(t)

	// 可見範圍：組織管理者（ORG_ADMINS_CAN_SEE_ALL_USERS 預設為 true）與 auditor 看得到所有使用者；
	// 組織成員看得到同組織的成員、superuser 與自己。
	m := want(t, e.Do(&e.MemberA, http.MethodGet, v1+"users/", nil), http.StatusOK)
	if got := names(t, m, "username"); !reflect.DeepEqual(got, []string{"adminA", "memberA", "super"}) {
		t.Errorf("member sees %v", got)
	}
	rec := e.Do(&e.Auditor, http.MethodGet, v1+"users/auditor/", nil)
	m = want(t, rec, http.StatusOK)
	wantKeys := []string{
		"id", "url", "related", "summary_fields", "created", "created_by", "modified", "modified_by",
		"username", "email", "first_name", "last_name", "last_login", "is_superuser", "is_platform_auditor", "managed",
	}
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("keys = %v", got)
	}
	if m["is_platform_auditor"] != true || m["password"] != nil {
		t.Errorf("auditor = %v", m)
	}

	// 建立：組織管理者可以（MANAGE_ORGANIZATION_AUTH 預設為 true），但不能建立 superuser。
	want(t, e.Do(&e.MemberA, http.MethodPost, v1+"users/", map[string]any{"username": "x"}), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodPost, v1+"users/", map[string]any{"username": "x", "is_superuser": true}), http.StatusForbidden)
	m = want(t, e.Do(&e.AdminA, http.MethodPost, v1+"users/", map[string]any{"username": "carol", "password": "pw1", "email": "c@example.com"}), http.StatusCreated)
	if m["username"] != "carol" || m["is_superuser"] != false {
		t.Errorf("created = %v", m)
	}
	carol := identity.User{ID: int64(m["id"].(float64)), Username: "carol"}
	if _, err := e.IDs.Authenticate(t.Context(), "carol", "pw1"); err != nil {
		t.Errorf("password not set: %v", err)
	}
	m = want(t, e.Do(&e.Super, http.MethodPost, v1+"users/", map[string]any{"username": "bad name!", "email": "nope"}), http.StatusBadRequest)
	if m["username"] == nil || m["email"] == nil {
		t.Errorf("validation = %v", m)
	}

	// 修改：自己可以改姓名，但不能改 email 與帳號；不屬於組織的使用者只有 superuser 能改。
	me := v1 + "users/" + id(e.MemberA.ID) + "/"
	m = want(t, e.Do(&e.MemberA, http.MethodPatch, me, map[string]any{"first_name": "M"}), http.StatusOK)
	if m["first_name"] != "M" {
		t.Errorf("self patch = %v", m)
	}
	m = want(t, e.Do(&e.MemberA, http.MethodPatch, me, map[string]any{"email": "m@example.com"}), http.StatusForbidden)
	if m["detail"] != "Email updates are restricted to administrators." {
		t.Errorf("email = %v", m)
	}
	m = want(t, e.Do(&e.MemberA, http.MethodPatch, me, map[string]any{"username": "m2"}), http.StatusForbidden)
	if m["detail"] != "Username updates are restricted to administrators." {
		t.Errorf("username = %v", m)
	}
	want(t, e.Do(&e.MemberA, http.MethodPatch, me, map[string]any{"is_superuser": true}), http.StatusForbidden)
	m = want(t, e.Do(&e.AdminA, http.MethodPatch, me, map[string]any{"email": "m@example.com"}), http.StatusOK)
	if m["email"] != "m@example.com" {
		t.Errorf("admin patch = %v", m)
	}
	want(t, e.Do(&e.AdminA, http.MethodPatch, v1+"users/"+id(carol.ID)+"/", map[string]any{"first_name": "C"}), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodPatch, v1+"users/"+id(e.Super.ID)+"/", map[string]any{"first_name": "S"}), http.StatusForbidden)

	// 對方在組織以外有權限（全域角色）時，組織管理者不能修改、重設密碼或刪除（ADR 0026）。
	dave := e.User("dave", false)
	e.Assign("Organization Member", dave, &e.OrgA.ID)
	e.Assign("Platform Auditor", dave, nil)
	dp := v1 + "users/" + id(dave.ID) + "/"
	want(t, e.Do(&e.AdminA, http.MethodPatch, dp, map[string]any{"password": "stolen"}), http.StatusForbidden)
	want(t, e.Do(&e.AdminA, http.MethodDelete, dp, nil), http.StatusForbidden)
	if _, err := e.IDs.Authenticate(t.Context(), "dave", "stolen"); err == nil {
		t.Error("adminA reset the password of a platform auditor")
	}
	want(t, e.Do(&e.Super, http.MethodPatch, dp, map[string]any{"first_name": "D"}), http.StatusOK)

	// 刪除：不能刪除自己。
	m = want(t, e.Do(&e.MemberA, http.MethodDelete, me, nil), http.StatusForbidden)
	if m["detail"] != "You can't delete yourself" {
		t.Errorf("delete self = %v", m)
	}
	want(t, e.Do(&e.AdminA, http.MethodDelete, me, nil), http.StatusNoContent)

	// me/：只有目前的使用者。
	m = want(t, e.Do(&e.Auditor, http.MethodGet, v1+"me/", nil), http.StatusOK)
	if got := names(t, m, "username"); m["count"].(float64) != 1 || !reflect.DeepEqual(got, []string{"auditor"}) {
		t.Errorf("me = %v", m)
	}
	if rec := e.Do(nil, http.MethodGet, v1+"me/", nil); rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "Session" {
		t.Errorf("me without credentials = %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	// 與 users/ 的列表相同：查詢參數有作用、不合法的參數回 400；OPTIONS 沒有 actions（#71）。
	if m := want(t, e.Do(&e.Auditor, http.MethodGet, v1+"me/?username=auditor", nil), http.StatusOK); m["count"].(float64) != 1 {
		t.Errorf("me?username=auditor = %v", m)
	}
	if m := want(t, e.Do(&e.Auditor, http.MethodGet, v1+"me/?username=memberA", nil), http.StatusOK); m["count"].(float64) != 0 {
		t.Errorf("me?username=memberA = %v", m)
	}
	want(t, e.Do(&e.Auditor, http.MethodGet, v1+"me/?page=2", nil), http.StatusNotFound)
	want(t, e.Do(&e.Auditor, http.MethodGet, v1+"me/?order_by=nope", nil), http.StatusBadRequest)
	m = want(t, e.Do(&e.Auditor, http.MethodOptions, v1+"me/", nil), http.StatusOK)
	if _, ok := m["actions"]; ok || m["name"] != "Me" {
		t.Errorf("me OPTIONS = %v", m)
	}
}

// TestUserFieldErrorOrder 對照 DRF 的 Serializer.to_internal_value：欄位依序驗證，欄位本身的錯誤
// 先累積，validate_<field> 的 PermissionDenied 立即回 403（不論其他欄位是否有錯）；欄位本身
// 不合法時不呼叫 validate_<field>。欄位順序為 username、email、…、is_superuser（#45）。
func TestUserFieldErrorOrder(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("x", 151)
	self := v1 + "users/" + id(e.MemberA.ID) + "/"
	const denied = "You do not have permission to perform this action."
	cases := []struct {
		name   string
		actor  *identity.User
		method string
		path   string
		body   map[string]any
		status int
		detail string   // 403 的 detail；空字串表示不檢查
		fields []string // 400 的欄位
	}{
		{"email 403 先於其他欄位的錯誤", &e.MemberA, http.MethodPatch, self,
			map[string]any{"email": "m2@example.com", "first_name": long}, http.StatusForbidden, "Email updates are restricted to administrators.", nil},
		{"username 403 先於 is_superuser 403", &e.MemberA, http.MethodPatch, self,
			map[string]any{"is_superuser": true, "username": "m2"}, http.StatusForbidden, "Username updates are restricted to administrators.", nil},
		{"username 格式錯誤時不檢查 username 的權限", &e.MemberA, http.MethodPatch, self,
			map[string]any{"username": "bad name!"}, http.StatusBadRequest, "", []string{"username"}},
		{"email 格式錯誤時改由 is_superuser 回 403", &e.MemberA, http.MethodPatch, self,
			map[string]any{"email": "nope", "is_superuser": true}, http.StatusForbidden, denied, nil},
		{"username 格式錯誤時仍檢查 email 的權限", &e.MemberA, http.MethodPatch, self,
			map[string]any{"username": "bad name!", "email": "m2@example.com"}, http.StatusForbidden, "Email updates are restricted to administrators.", nil},
		{"is_superuser 403 先於其他欄位的錯誤", &e.MemberA, http.MethodPatch, self,
			map[string]any{"is_superuser": true, "last_name": long}, http.StatusForbidden, denied, nil},
		{"PUT 缺少 username 時 is_superuser 403 優先", &e.MemberA, http.MethodPut, self,
			map[string]any{"is_superuser": true}, http.StatusForbidden, denied, nil},
		{"建立：is_superuser 403 先於格式錯誤", &e.AdminA, http.MethodPost, v1 + "users/",
			map[string]any{"username": "bad name!", "is_superuser": true}, http.StatusForbidden, denied, nil},
		{"格式錯誤與其他欄位錯誤一起回傳", &e.AdminA, http.MethodPatch, self,
			map[string]any{"email": "nope", "first_name": long}, http.StatusBadRequest, "", []string{"email", "first_name"}},
		// 帳號的唯一性是欄位驗證（DRF 的 UniqueValidator，#67）。
		// 不能設定帳號的 actor 不查詢唯一性，帳號存不存在都回 403，不能藉此列舉帳號（與 DRF 不同）。
		{"非管理者：帳號已存在也回 403", &e.MemberA, http.MethodPatch, self,
			map[string]any{"username": "adminA"}, http.StatusForbidden, "Username updates are restricted to administrators.", nil},
		{"非管理者：帳號不存在也回 403", &e.MemberA, http.MethodPatch, self,
			map[string]any{"username": "nobody"}, http.StatusForbidden, "Username updates are restricted to administrators.", nil},
		{"帳號重複時不檢查 username 的權限、仍檢查其他欄位的權限", &e.AdminA, http.MethodPatch, self,
			map[string]any{"username": "adminA", "is_superuser": true}, http.StatusForbidden, denied, nil},
		{"帳號重複與其他欄位錯誤一起回傳", &e.AdminA, http.MethodPatch, self,
			map[string]any{"username": "adminA", "email": "nope"}, http.StatusBadRequest, "", []string{"email", "username"}},
		{"建立：帳號重複與其他欄位錯誤一起回傳", &e.AdminA, http.MethodPost, v1 + "users/",
			map[string]any{"username": "memberA", "first_name": long}, http.StatusBadRequest, "", []string{"first_name", "username"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := want(t, e.Do(tc.actor, tc.method, tc.path, tc.body), tc.status)
			if tc.detail != "" && m["detail"] != tc.detail {
				t.Errorf("detail = %v, want %q", m["detail"], tc.detail)
			}
			if tc.fields != nil {
				got := slices.Sorted(maps.Keys(m))
				if !slices.Equal(got, tc.fields) {
					t.Errorf("fields = %v, want %v", m, tc.fields)
				}
			}
		})
	}
	// 訊息與 Django 相同；維持自己的帳號不算重複。
	m := want(t, e.Do(&e.AdminA, http.MethodPatch, self, map[string]any{"username": " adminA "}), http.StatusBadRequest)
	if !reflect.DeepEqual(m, map[string]any{"username": []any{"A user with that username already exists."}}) {
		t.Errorf("duplicate username = %v", m)
	}
	want(t, e.Do(&e.MemberA, http.MethodPatch, self, map[string]any{"username": "memberA"}), http.StatusOK)

	got, err := e.IDs.GetUser(t.Context(), e.MemberA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Username != "memberA" || got.Email != "" || got.FirstName != "" || got.LastName != "" || got.IsSuperuser {
		t.Errorf("memberA changed: %+v", got)
	}
}

// login 以 gateway 的 login/ 登入，回傳 Cookie header。
func login(e *env, u identity.User) string {
	e.T.Helper()
	want(e.T, e.Do(nil, http.MethodGet, v1+"login/", nil), http.StatusOK)
	req := httptest.NewRequestWithContext(e.T.Context(), http.MethodPost, v1+"login/",
		strings.NewReader(url.Values{"username": {u.Username}, "password": {pw}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.H.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		e.T.Fatalf("login status = %d, body = %s", rec.Code, rec.Body)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.CookieName {
			return "Cookie: " + c.Name + "=" + c.Value
		}
	}
	e.T.Fatal("no session cookie")
	return ""
}

func TestSession(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	cookie := login(e, e.MemberA)

	// 讓 session 接近過期；GET 不延長，POST 延長。
	if _, err := e.Pool.Exec(ctx, "UPDATE sessions SET expires = now() + interval '100 seconds'"); err != nil {
		t.Fatal(err)
	}
	rec := e.Do(nil, http.MethodGet, v1+"session/", nil, cookie)
	m := want(t, rec, http.StatusOK)
	if s := m["expires_in_seconds"].(float64); s < 90 || s > 100 || rec.Header().Get("Set-Cookie") != "" {
		t.Errorf("GET session = %v, Set-Cookie = %q", m, rec.Header().Get("Set-Cookie"))
	}
	rec = e.Do(nil, http.MethodPost, v1+"session/", map[string]any{}, cookie)
	m = want(t, rec, http.StatusOK)
	if s := m["expires_in_seconds"].(float64); s < 1700 || rec.Header().Get("Set-Cookie") == "" {
		t.Errorf("POST session = %v, Set-Cookie = %q", m, rec.Header().Get("Set-Cookie"))
	}
	// 逾時被調短而到期時間超過新的逾時：GET 也縮短，回報的剩餘時間不大於逾時（#43）。
	e.Setting("SESSION_COOKIE_AGE", 600)
	rec = e.Do(nil, http.MethodGet, v1+"session/", nil, cookie)
	m = want(t, rec, http.StatusOK)
	if s := m["expires_in_seconds"].(float64); s > 600 || s < 590 {
		t.Errorf("GET session after shortening = %v", m)
	}
	// 縮短時重送 cookie（MaxAge 是新的逾時），之後一般的 GET 不送。
	if c := rec.Result().Cookies(); len(c) != 1 || c[0].MaxAge != 600 {
		t.Errorf("GET session after shortening cookies = %v", c)
	}
	var left float64
	err := e.Pool.QueryRow(ctx, "SELECT EXTRACT(EPOCH FROM expires - now()) FROM sessions WHERE user_id = $1", e.MemberA.ID).Scan(&left)
	if err != nil || left > 600 {
		t.Errorf("stored remaining = %v, %v", left, err)
	}
	rec = e.Do(nil, http.MethodGet, v1+"session/", nil, cookie)
	if want(t, rec, http.StatusOK); rec.Header().Get("Set-Cookie") != "" {
		t.Errorf("second GET Set-Cookie = %q", rec.Header().Get("Set-Cookie"))
	}
	// 其他驗證方式沒有 session。
	want(t, e.Do(&e.MemberA, http.MethodGet, v1+"session/", nil), http.StatusNotFound)

	// 管理者修改他人的密碼：對方所有的 session 都刪除。
	erin := e.User("erin", false)
	e.Assign("Organization Member", erin, &e.OrgA.ID)
	s1, s2 := login(e, erin), login(e, erin)
	want(t, e.Do(&e.AdminA, http.MethodPatch, v1+"users/"+id(erin.ID)+"/", map[string]any{"password": "new"}), http.StatusOK)
	want(t, e.Do(nil, http.MethodGet, v1+"me/", nil, s1), http.StatusUnauthorized)
	want(t, e.Do(nil, http.MethodGet, v1+"me/", nil, s2), http.StatusUnauthorized)

	// 修改密碼：自己的 session 保留，其他的刪除。
	other := login(e, e.MemberA)
	want(t, e.Do(nil, http.MethodPatch, v1+"users/"+id(e.MemberA.ID)+"/", map[string]any{"password": "new"}, cookie), http.StatusOK)
	want(t, e.Do(nil, http.MethodGet, v1+"me/", nil, cookie), http.StatusOK)
	want(t, e.Do(nil, http.MethodGet, v1+"me/", nil, other), http.StatusUnauthorized)

	// 登出。
	rec = e.Do(nil, http.MethodPost, v1+"logout/", map[string]any{}, cookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("logout = %d", rec.Code)
	}
	want(t, e.Do(nil, http.MethodGet, v1+"me/", nil, cookie), http.StatusUnauthorized)
}

// 修改密碼與刪除 session 在同一個交易中：刪除 session 失敗時整個 rollback，回 500。
func TestUserUpdateRollback(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	cookie := login(e, e.MemberA)
	if _, err := e.Pool.Exec(ctx, `CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected failure'; END $$;
		CREATE TRIGGER fail BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION fail()`); err != nil {
		t.Fatal(err)
	}
	path := v1 + "users/" + id(e.MemberA.ID) + "/"
	want(t, e.Do(&e.AdminA, http.MethodPatch, path, map[string]any{"first_name": "X", "password": "new"}), http.StatusInternalServerError)
	if _, err := e.IDs.Authenticate(ctx, "memberA", pw); err != nil {
		t.Errorf("password changed despite rollback: %v", err)
	}
	if u, err := e.IDs.GetUser(ctx, e.MemberA.ID); err != nil || u.FirstName != "" {
		t.Errorf("user = %+v, %v", u, err)
	}
	want(t, e.Do(nil, http.MethodGet, v1+"me/", nil, cookie), http.StatusOK)
}

// 交易中以鎖住後的 target 與 actor 重新檢查欄位的權限（checkFields）：預先檢查通過之後、取得鎖之前
// 發生以下變更時，請求要被拒絕。
//   - actor 失去組織管理者：不能再修改對方的 email。
//   - target 被改名：請求中原本與 target 相同的 username 變成修改，自己不能修改帳號。
func TestUserFieldsRecheckedUnderLock(t *testing.T) {
	cases := []struct {
		name   string
		actor  func(e *env) identity.User
		sql    []string // 在持有 memberA 的鎖的交易中執行，$1 為 actor 的 id
		body   map[string]any
		detail string
		check  func(t *testing.T, u identity.User)
	}{
		{
			name:  "actor loses admin",
			actor: func(e *env) identity.User { return e.AdminA },
			sql:   []string{"DELETE FROM role_user_assignments WHERE user_id = $1"},
			body:  map[string]any{"email": "x@example.com"},
			check: func(t *testing.T, u identity.User) {
				if u.Email != "" {
					t.Errorf("email changed after the actor lost admin: %q", u.Email)
				}
			},
		},
		{
			name:   "target renamed",
			actor:  func(e *env) identity.User { return e.MemberA },
			sql:    []string{"UPDATE users SET username = 'renamed' WHERE id = $1"},
			body:   map[string]any{"username": "memberA"},
			detail: "Username updates are restricted to administrators.",
			check: func(t *testing.T, u identity.User) {
				if u.Username != "renamed" {
					t.Errorf("username = %q, want renamed", u.Username)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := t.Context()
			actor := tc.actor(e)
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", e.MemberA.ID); err != nil {
				t.Fatal(err)
			}
			for _, q := range tc.sql {
				if _, err := tx.Exec(ctx, q, actor.ID); err != nil {
					t.Fatal(err)
				}
			}
			done := e.Async(&actor, http.MethodPatch, v1+"users/"+id(e.MemberA.ID)+"/", tc.body)
			e.WaitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			m := want(t, e.Await(done), http.StatusForbidden)
			if tc.detail != "" && m["detail"] != tc.detail {
				t.Errorf("detail = %v, want %q", m["detail"], tc.detail)
			}
			u, err := e.IDs.GetUser(ctx, e.MemberA.ID)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, u)
		})
	}
}

// 修改、刪除使用者時在交易中鎖住 target 與 actor，以最新的內容重新檢查權限。預先檢查通過之後、
// 取得鎖之前發生以下變更時，請求要被拒絕：
//   - target 被升為 superuser（組織管理者不能修改，也不能把他降回一般使用者）。
//   - actor 被取消 superuser（不能再以 superuser 的權限修改）。
func TestUserWriteRechecksUnderLock(t *testing.T) {
	type change struct {
		name  string
		actor func(e *env) identity.User
		sql   string
		user  func(e *env, actor identity.User) int64
	}
	changes := []change{
		{
			name:  "target promoted",
			actor: func(e *env) identity.User { return e.AdminA },
			sql:   "UPDATE users SET is_superuser = true WHERE id = $1",
			user:  func(e *env, _ identity.User) int64 { return e.MemberA.ID },
		},
		{
			name:  "actor demoted",
			actor: func(e *env) identity.User { return e.User("super2", true) },
			sql:   "UPDATE users SET is_superuser = false WHERE id = $1",
			user:  func(_ *env, actor identity.User) int64 { return actor.ID },
		},
	}
	for _, ch := range changes {
		for _, m := range []struct {
			method string
			body   any
		}{
			{http.MethodPatch, map[string]any{"password": "stolen"}},
			{http.MethodDelete, nil},
		} {
			t.Run(ch.name+"/"+m.method, func(t *testing.T) {
				e := newEnv(t)
				ctx := t.Context()
				actor := ch.actor(e)
				tx, err := e.Pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, ch.sql, ch.user(e, actor)); err != nil {
					t.Fatal(err)
				}
				done := e.Async(&actor, m.method, v1+"users/"+id(e.MemberA.ID)+"/", m.body)
				e.WaitForLockWaiters(1)
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				want(t, e.Await(done), http.StatusForbidden)
				if _, err := e.IDs.GetUser(ctx, e.MemberA.ID); err != nil {
					t.Errorf("memberA: %v", err)
				}
				if _, err := e.IDs.Authenticate(ctx, "memberA", "stolen"); err == nil {
					t.Error("password changed after the permission was lost")
				}
			})
		}
	}
}

// 驗證之後、取得鎖之前 actor 被取消 superuser：不能把自己（修改自己的路徑）或別人升為 superuser。
func TestUserUpdateRechecksSuperuserUnderLock(t *testing.T) {
	for _, self := range []bool{true, false} {
		t.Run(fmt.Sprintf("self=%t", self), func(t *testing.T) {
			e := newEnv(t)
			ctx := t.Context()
			s2 := e.User("super2", true)
			e.Assign("Organization Admin", s2, &e.OrgA.ID)
			target := e.MemberA
			if self {
				target = s2
			}
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "UPDATE users SET is_superuser = false WHERE id = $1", s2.ID); err != nil {
				t.Fatal(err)
			}
			done := e.Async(&s2, http.MethodPatch, v1+"users/"+id(target.ID)+"/", map[string]any{"is_superuser": true})
			e.WaitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			want(t, e.Await(done), http.StatusForbidden)
			if u, err := e.IDs.GetUser(ctx, target.ID); err != nil || u.IsSuperuser {
				t.Errorf("target = %+v, %v", u, err)
			}
		})
	}
}

// actor 在等鎖時被刪除（例如兩個管理者互相刪除）：視為驗證失效回 401，不是 500。
// WWW-Authenticate 是 gateway 的 challenge，detail 與下一個請求相同：Basic 為帳號或密碼錯誤，
// session（隨使用者刪除）為沒有提供憑證。
func TestUserWriteActorDeletedUnderLock(t *testing.T) {
	tests := []struct {
		name    string
		session bool
		method  string
		path    func(e *env) string
		body    any
		detail  string
	}{
		{"delete", false, http.MethodDelete, func(e *env) string { return v1 + "users/" + id(e.MemberA.ID) + "/" }, nil, "Invalid username/password."},
		{"create", false, http.MethodPost, func(*env) string { return v1 + "users/" }, map[string]any{"username": "x"}, "Invalid username/password."},
		{"update by session", true, http.MethodPatch, func(e *env) string { return v1 + "users/" + id(e.MemberA.ID) + "/" }, map[string]any{"first_name": "X"}, "Authentication credentials were not provided."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := t.Context()
			admin2 := e.User("admin2", false)
			e.Assign("Organization Admin", admin2, &e.OrgA.ID)
			u, headers := &admin2, []string(nil)
			if tt.session {
				u, headers = nil, []string{login(e, admin2)}
			}
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "DELETE FROM users WHERE id = $1", admin2.ID); err != nil {
				t.Fatal(err)
			}
			done := e.Async(u, tt.method, tt.path(e), tt.body, headers...)
			e.WaitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			rec := e.Await(done)
			m := want(t, rec, http.StatusUnauthorized)
			if rec.Header().Get("WWW-Authenticate") != "Session" || m["detail"] != tt.detail {
				t.Errorf("WWW-Authenticate = %q, detail = %v", rec.Header().Get("WWW-Authenticate"), m["detail"])
			}
			if _, err := e.IDs.GetUser(ctx, e.MemberA.ID); err != nil {
				t.Errorf("memberA: %v", err)
			}
			var n int
			if err := e.Pool.QueryRow(ctx, "SELECT count(*) FROM users WHERE username = 'x'").Scan(&n); err != nil || n != 0 {
				t.Errorf("user x created by a deleted actor: %d, %v", n, err)
			}
		})
	}
}

// 建立使用者時在交易中鎖住 actor 重新檢查：驗證之後被取消 superuser 的組織管理者，
// 仍可以建立一般使用者，但不能建立 superuser。
func TestUserCreateRechecksSuperuserUnderLock(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	s2 := e.User("super2", true)
	e.Assign("Organization Admin", s2, &e.OrgA.ID)
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "UPDATE users SET is_superuser = false WHERE id = $1", s2.ID); err != nil {
		t.Fatal(err)
	}
	done := e.Async(&s2, http.MethodPost, v1+"users/", map[string]any{"username": "x", "password": "p", "is_superuser": true})
	e.WaitForLockWaiters(1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	want(t, e.Await(done), http.StatusForbidden)
	if _, err := e.IDs.Authenticate(ctx, "x", "p"); err == nil {
		t.Error("a demoted superuser created a superuser")
	}
	want(t, e.Do(&s2, http.MethodPost, v1+"users/", map[string]any{"username": "y"}), http.StatusCreated)
}

// 交易中不向連線池要連線：連線池只有 2 條、2 個請求都在交易中等同一個使用者的鎖時，
// 拿到鎖的請求要能完成，不會因為等不到連線而卡住。
func TestUserUpdateDoesNotNeedPoolInTx(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	sep := "?"
	if strings.Contains(e.URL, "?") {
		sep = "&"
	}
	small, err := store.Open(ctx, e.URL+sep+"pool_max_conns=2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(small.Close)
	e.H = e.Handler(small)

	release := e.LockUsers(e.MemberA.ID)
	path := v1 + "users/" + id(e.MemberA.ID) + "/"
	a := e.Async(&e.AdminA, http.MethodPatch, path, map[string]any{"first_name": "A"})
	b := e.Async(&e.AdminA, http.MethodPatch, path, map[string]any{"first_name": "B"})
	e.WaitForLockWaiters(2)
	release()
	want(t, e.Await(a), http.StatusOK)
	want(t, e.Await(b), http.StatusOK)
}

// 兩個管理者同時互相修改：寫入 modified_by 時外鍵檢查要鎖住 actor，target 與 actor 依 id 的
// 順序一起鎖住，不會 deadlock（否則其中一個請求在 deadlock_timeout 後回 500）。
func TestMutualUserUpdateNoDeadlock(t *testing.T) {
	e := newEnv(t)
	admin2 := e.User("admin2", false)
	e.Assign("Organization Admin", admin2, &e.OrgA.ID)
	release := e.LockUsers(e.AdminA.ID, admin2.ID)
	a := e.Async(&e.AdminA, http.MethodPatch, v1+"users/"+id(admin2.ID)+"/", map[string]any{"first_name": "A"})
	b := e.Async(&admin2, http.MethodPatch, v1+"users/"+id(e.AdminA.ID)+"/", map[string]any{"first_name": "B"})
	e.WaitForLockWaiters(2)
	release()
	want(t, e.Await(a), http.StatusOK)
	want(t, e.Await(b), http.StatusOK)
}

// 資料庫中已存的值不符合目前的規則時，PATCH 其他欄位與密碼仍然成功；送出的欄位仍然驗證（#68）。
func TestUserPatchWithStoredInvalidValue(t *testing.T) {
	e := apitest.New(t)
	if _, err := e.Pool.Exec(t.Context(), "UPDATE users SET email = 'not-an-email' WHERE id = $1", e.MemberA.ID); err != nil {
		t.Fatal(err)
	}
	path := v1 + "users/" + id(e.MemberA.ID) + "/"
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
	users := v1 + "users/"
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
	// 非管理者送出全形、正規化後等於自己的帳號：checkFields 比較正規化後的值，沒有修改，放行。
	m = want(t, e.Do(&e.MemberA, http.MethodPatch, users+id(e.MemberA.ID)+"/", map[string]any{"username": "ｍｅｍｂｅｒＡ"}), http.StatusOK)
	if m["username"] != "memberA" {
		t.Errorf("PATCH self ｍｅｍｂｅｒＡ = %v", m["username"])
	}
}
