package gateway_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/api"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

const pw = "s3cret"

// env 是以實際資料庫組成的 API handler 與一組使用者：
//
//   - super：superuser。
//   - auditor：Platform Auditor。
//   - adminA：組織 A 的 Organization Admin。
//   - memberA：組織 A 的 Organization Member。
//   - outsider：沒有任何角色。
type env struct {
	t                                         *testing.T
	h                                         http.Handler
	url                                       string
	pool                                      *pgxpool.Pool
	ids                                       *identity.Service
	rbac                                      *rbac.Service
	orgA, orgB                                identity.Organization
	super, auditor, adminA, memberA, outsider identity.User
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := t.Context()
	url := storetest.NewDatabase(t)
	pool, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, url: url, pool: pool}
	e.h = e.handler(pool)
	e.ids = newIdentity(pool)
	e.rbac = rbac.New(pool, settings.NewStore(settings.NewDefaultRegistry(), pool, slog.New(slog.DiscardHandler)))
	e.orgA, e.orgB = e.org("A"), e.org("B")
	e.super = e.user("super", true)
	e.auditor = e.user("auditor", false)
	e.adminA = e.user("adminA", false)
	e.memberA = e.user("memberA", false)
	e.outsider = e.user("outsider", false)
	e.assign("Platform Auditor", e.auditor, nil)
	e.assign("Organization Admin", e.adminA, &e.orgA.ID)
	e.assign("Organization Member", e.memberA, &e.orgA.ID)
	return e
}

func newIdentity(pool *pgxpool.Pool) *identity.Service {
	fast := password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	return identity.New(pool, password.New(fast, 0), slog.New(slog.DiscardHandler))
}

// handler 以 pool 組成 API handler。
func (e *env) handler(pool *pgxpool.Pool) http.Handler {
	logger := slog.New(slog.DiscardHandler)
	st := settings.NewStore(settings.NewDefaultRegistry(), pool, logger)
	return api.NewHandler(api.Options{
		Version: "1", Node: "n", Settings: st, Users: newIdentity(pool), RBAC: rbac.New(pool, st),
		Sessions: auth.NewSessions(pool, true), DB: pool, Logger: logger,
	})
}

func (e *env) user(name string, superuser bool) identity.User {
	e.t.Helper()
	u, err := e.ids.CreateUser(e.t.Context(), nil, identity.User{Username: name, IsSuperuser: superuser}, pw)
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

func (e *env) org(name string) identity.Organization {
	e.t.Helper()
	o, err := e.ids.CreateOrganization(e.t.Context(), nil, identity.Organization{Name: name})
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

func (e *env) team(name string, org identity.Organization) identity.Team {
	e.t.Helper()
	tm, err := e.ids.CreateTeam(e.t.Context(), nil, identity.Team{Name: name, OrganizationID: org.ID})
	if err != nil {
		e.t.Fatal(err)
	}
	return tm
}

func (e *env) assign(role string, u identity.User, obj *int64) {
	e.t.Helper()
	rd, err := e.rbac.GetRoleDefinitionByName(e.t.Context(), role)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.rbac.AssignUser(e.t.Context(), nil, rd.ID, u.ID, obj); err != nil {
		e.t.Fatal(err)
	}
}

// do 以 u 的 Basic 驗證送出請求（u 為 nil 時不帶憑證）。
func (e *env) do(u *identity.User, method, path string, body any, headers ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequestWithContext(e.t.Context(), method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if u != nil {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.Username+":"+pw)))
	}
	for _, h := range headers {
		k, v, _ := strings.Cut(h, ": ")
		req.Header.Add(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// want 確認狀態碼，並回傳解析後的內容。
func want(t *testing.T, rec *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, status, rec.Body)
	}
	var m map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("body %s: %v", rec.Body, err)
		}
	}
	return m
}

// names 回傳列表結果的 field 值。
func names(t *testing.T, m map[string]any, field string) []string {
	t.Helper()
	var out []string
	for _, r := range m["results"].([]any) {
		out = append(out, r.(map[string]any)[field].(string))
	}
	return out
}

// keys 回傳 JSON 物件的 key，依出現的順序。
func keys(t *testing.T, raw []byte) []string {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(raw))
	if _, err := d.Token(); err != nil {
		t.Fatal(err)
	}
	var out []string
	for d.More() {
		k, err := d.Token()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, k.(string))
		var skip json.RawMessage
		if err := d.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func id(n int64) string { return strconv.FormatInt(n, 10) }

const v1 = "/api/gateway/v1/"

func TestRoot(t *testing.T) {
	e := newEnv(t)
	m := want(t, e.do(nil, http.MethodGet, v1, nil), http.StatusOK)
	if m["users"] != v1+"users/" || m["session"] != v1+"session/" {
		t.Errorf("root = %v", m)
	}
	rec := e.do(nil, http.MethodGet, v1+"users/", nil)
	want(t, rec, http.StatusUnauthorized)
	if got := rec.Header().Get("WWW-Authenticate"); got != "Session" {
		t.Errorf("WWW-Authenticate = %q", got)
	}
}

func TestOrganizations(t *testing.T) {
	e := newEnv(t)
	e.org("C")

	// 可見範圍。
	m := want(t, e.do(&e.memberA, http.MethodGet, v1+"organizations/", nil), http.StatusOK)
	if got := names(t, m, "name"); !reflect.DeepEqual(got, []string{"A"}) {
		t.Errorf("member sees %v", got)
	}
	m = want(t, e.do(&e.auditor, http.MethodGet, v1+"organizations/", nil), http.StatusOK)
	if m["count"].(float64) != 3 {
		t.Errorf("auditor count = %v", m["count"])
	}
	want(t, e.do(&e.memberA, http.MethodGet, v1+"organizations/"+id(e.orgB.ID)+"/", nil), http.StatusNotFound)
	want(t, e.do(&e.memberA, http.MethodGet, v1+"organizations/A/", nil), http.StatusOK)

	// 建立：只有全域的 add_organization（superuser）。
	want(t, e.do(&e.adminA, http.MethodPost, v1+"organizations/", map[string]any{"name": "D"}), http.StatusForbidden)
	rec := e.do(&e.super, http.MethodPost, v1+"organizations/", map[string]any{"name": "D", "description": "d"})
	m = want(t, rec, http.StatusCreated)
	wantKeys := []string{"id", "url", "related", "summary_fields", "created", "created_by", "modified", "modified_by", "name", "description", "managed"}
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("keys = %v", got)
	}
	newID := int64(m["id"].(float64))
	if rec.Header().Get("Location") != v1+"organizations/"+id(newID)+"/" || m["created_by"].(float64) != float64(e.super.ID) {
		t.Errorf("created = %v, Location = %q", m, rec.Header().Get("Location"))
	}
	sf := m["summary_fields"].(map[string]any)
	if sf["created_by"].(map[string]any)["username"] != "super" {
		t.Errorf("summary_fields = %v", sf)
	}
	related := m["related"].(map[string]any)
	if related["teams"] != v1+"organizations/"+id(newID)+"/teams/" || related["created_by"] != v1+"users/"+id(e.super.ID)+"/" {
		t.Errorf("related = %v", related)
	}
	m = want(t, e.do(&e.super, http.MethodPost, v1+"organizations/", map[string]any{"name": "D"}), http.StatusBadRequest)
	if m["name"] == nil {
		t.Errorf("duplicate name = %v", m)
	}

	// 修改與刪除：看得到但沒有權限時 403，看不到時 404。
	a := v1 + "organizations/" + id(e.orgA.ID) + "/"
	want(t, e.do(&e.memberA, http.MethodPatch, a, map[string]any{"description": "x"}), http.StatusForbidden)
	want(t, e.do(&e.adminA, http.MethodPatch, v1+"organizations/"+id(e.orgB.ID)+"/", map[string]any{"description": "x"}), http.StatusNotFound)
	m = want(t, e.do(&e.adminA, http.MethodPatch, a, map[string]any{"description": "x"}), http.StatusOK)
	if m["description"] != "x" || m["name"] != "A" || m["modified_by"].(float64) != float64(e.adminA.ID) {
		t.Errorf("patched = %v", m)
	}
	want(t, e.do(&e.adminA, http.MethodPut, a, map[string]any{"description": "y"}), http.StatusBadRequest)
	want(t, e.do(&e.memberA, http.MethodDelete, a, nil), http.StatusForbidden)
	want(t, e.do(&e.super, http.MethodDelete, v1+"organizations/"+id(newID)+"/", nil), http.StatusNoContent)
}

func TestOptions(t *testing.T) {
	e := newEnv(t)
	rec := e.do(&e.super, http.MethodOptions, v1+"organizations/", nil)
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
	m = want(t, e.do(&e.memberA, http.MethodOptions, v1+"organizations/", nil), http.StatusOK)
	if m["actions"] != nil {
		t.Errorf("member actions = %v", m["actions"])
	}
	a := v1 + "organizations/" + id(e.orgA.ID) + "/"
	m = want(t, e.do(&e.adminA, http.MethodOptions, a, nil), http.StatusOK)
	if m["actions"].(map[string]any)["PUT"] == nil {
		t.Errorf("admin detail actions = %v", m["actions"])
	}
	m = want(t, e.do(&e.memberA, http.MethodOptions, a, nil), http.StatusOK)
	if m["actions"] != nil {
		t.Errorf("member detail actions = %v", m["actions"])
	}
	// 子列表也是 DRF 的 SimpleMetadata，沒有 AWX 的 types 等欄位（ADR 0026）。
	rec = e.do(&e.super, http.MethodOptions, v1+"organizations/"+id(e.orgA.ID)+"/teams/", nil)
	want(t, rec, http.StatusOK)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{"name", "description", "renders", "parses"}) {
		t.Errorf("sublist metadata keys = %v", got)
	}
	// 團隊：在任一個組織有 add_team 就列出 POST。
	m = want(t, e.do(&e.adminA, http.MethodOptions, v1+"teams/", nil), http.StatusOK)
	if m["actions"].(map[string]any)["POST"] == nil {
		t.Errorf("team actions = %v", m["actions"])
	}
	m = want(t, e.do(&e.adminA, http.MethodOptions, v1+"users/", nil), http.StatusOK)
	pwField := m["actions"].(map[string]any)["POST"].(map[string]any)["password"].(map[string]any)
	if pwField["type"] != "string" || pwField["read_only"] != false {
		t.Errorf("password = %v", pwField)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTeams(t *testing.T) {
	e := newEnv(t)
	e.team("B1", e.orgB)

	m := want(t, e.do(&e.memberA, http.MethodGet, v1+"teams/", nil), http.StatusOK)
	if m["count"].(float64) != 0 {
		t.Errorf("member sees %v", m["results"])
	}

	// 在自己管理的組織建立團隊。
	rec := e.do(&e.adminA, http.MethodPost, v1+"teams/", map[string]any{"name": "A1", "organization": e.orgA.ID})
	m = want(t, rec, http.StatusCreated)
	wantKeys := []string{"id", "url", "related", "summary_fields", "created", "created_by", "modified", "modified_by", "name", "organization", "description"}
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("keys = %v", got)
	}
	sf := m["summary_fields"].(map[string]any)
	if o := sf["organization"].(map[string]any); o["name"] != "A" {
		t.Errorf("summary organization = %v", o)
	}
	if m["related"].(map[string]any)["organization"] != v1+"organizations/"+id(e.orgA.ID)+"/" {
		t.Errorf("related = %v", m["related"])
	}
	a1 := int64(m["id"].(float64))

	// 其他組織：403 與欄位訊息；組織不存在：400。
	m = want(t, e.do(&e.adminA, http.MethodPost, v1+"teams/", map[string]any{"name": "X", "organization": e.orgB.ID}), http.StatusForbidden)
	if !reflect.DeepEqual(m, map[string]any{"organization": []any{"You do not have permission to use this object."}}) {
		t.Errorf("forbidden body = %v", m)
	}
	m = want(t, e.do(&e.adminA, http.MethodPost, v1+"teams/", map[string]any{"name": "X", "organization": 999999}), http.StatusBadRequest)
	if m["organization"] == nil {
		t.Errorf("invalid pk body = %v", m)
	}
	want(t, e.do(&e.adminA, http.MethodPost, v1+"teams/", map[string]any{"name": "A1", "organization": e.orgA.ID}), http.StatusBadRequest)

	// named URL、組織的團隊列表。
	m = want(t, e.do(&e.memberA, http.MethodGet, v1+"teams/A1++A/", nil), http.StatusOK)
	if int64(m["id"].(float64)) != a1 {
		t.Errorf("named url = %v", m)
	}
	m = want(t, e.do(&e.adminA, http.MethodGet, v1+"organizations/"+id(e.orgA.ID)+"/teams/", nil), http.StatusOK)
	if got := names(t, m, "name"); !reflect.DeepEqual(got, []string{"A1"}) {
		t.Errorf("org teams = %v", got)
	}

	// 移到沒有 add_team 的組織：403；組織成員不能修改。
	path := v1 + "teams/" + id(a1) + "/"
	want(t, e.do(&e.adminA, http.MethodPatch, path, map[string]any{"organization": e.orgB.ID}), http.StatusForbidden)
	want(t, e.do(&e.memberA, http.MethodPatch, path, map[string]any{"description": "x"}), http.StatusForbidden)
	m = want(t, e.do(&e.adminA, http.MethodPatch, path, map[string]any{"description": "x"}), http.StatusOK)
	if m["description"] != "x" {
		t.Errorf("patched = %v", m)
	}
	want(t, e.do(&e.super, http.MethodPatch, path, map[string]any{"organization": e.orgB.ID}), http.StatusOK)
	// 組織管理者看得到所有團隊（ORG_ADMINS_CAN_SEE_ALL_USERS），但不能刪除其他組織的團隊。
	want(t, e.do(&e.adminA, http.MethodDelete, path, nil), http.StatusForbidden)
	want(t, e.do(&e.memberA, http.MethodDelete, path, nil), http.StatusNotFound)
	want(t, e.do(&e.super, http.MethodDelete, path, nil), http.StatusNoContent)
}

func TestUsers(t *testing.T) {
	e := newEnv(t)

	// 可見範圍：組織管理者（ORG_ADMINS_CAN_SEE_ALL_USERS 預設為 true）與 auditor 看得到所有使用者；
	// 組織成員看得到同組織的成員、superuser 與自己。
	m := want(t, e.do(&e.memberA, http.MethodGet, v1+"users/", nil), http.StatusOK)
	if got := names(t, m, "username"); !reflect.DeepEqual(got, []string{"adminA", "memberA", "super"}) {
		t.Errorf("member sees %v", got)
	}
	rec := e.do(&e.auditor, http.MethodGet, v1+"users/auditor/", nil)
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
	want(t, e.do(&e.memberA, http.MethodPost, v1+"users/", map[string]any{"username": "x"}), http.StatusForbidden)
	want(t, e.do(&e.adminA, http.MethodPost, v1+"users/", map[string]any{"username": "x", "is_superuser": true}), http.StatusForbidden)
	m = want(t, e.do(&e.adminA, http.MethodPost, v1+"users/", map[string]any{"username": "carol", "password": "pw1", "email": "c@example.com"}), http.StatusCreated)
	if m["username"] != "carol" || m["is_superuser"] != false {
		t.Errorf("created = %v", m)
	}
	carol := identity.User{ID: int64(m["id"].(float64)), Username: "carol"}
	if _, err := e.ids.Authenticate(t.Context(), "carol", "pw1"); err != nil {
		t.Errorf("password not set: %v", err)
	}
	m = want(t, e.do(&e.super, http.MethodPost, v1+"users/", map[string]any{"username": "bad name!", "email": "nope"}), http.StatusBadRequest)
	if m["username"] == nil || m["email"] == nil {
		t.Errorf("validation = %v", m)
	}

	// 修改：自己可以改姓名，但不能改 email 與帳號；不屬於組織的使用者只有 superuser 能改。
	me := v1 + "users/" + id(e.memberA.ID) + "/"
	m = want(t, e.do(&e.memberA, http.MethodPatch, me, map[string]any{"first_name": "M"}), http.StatusOK)
	if m["first_name"] != "M" {
		t.Errorf("self patch = %v", m)
	}
	m = want(t, e.do(&e.memberA, http.MethodPatch, me, map[string]any{"email": "m@example.com"}), http.StatusForbidden)
	if m["detail"] != "Email updates are restricted to administrators." {
		t.Errorf("email = %v", m)
	}
	m = want(t, e.do(&e.memberA, http.MethodPatch, me, map[string]any{"username": "m2"}), http.StatusForbidden)
	if m["detail"] != "Username updates are restricted to administrators." {
		t.Errorf("username = %v", m)
	}
	want(t, e.do(&e.memberA, http.MethodPatch, me, map[string]any{"is_superuser": true}), http.StatusForbidden)
	m = want(t, e.do(&e.adminA, http.MethodPatch, me, map[string]any{"email": "m@example.com"}), http.StatusOK)
	if m["email"] != "m@example.com" {
		t.Errorf("admin patch = %v", m)
	}
	want(t, e.do(&e.adminA, http.MethodPatch, v1+"users/"+id(carol.ID)+"/", map[string]any{"first_name": "C"}), http.StatusForbidden)
	want(t, e.do(&e.adminA, http.MethodPatch, v1+"users/"+id(e.super.ID)+"/", map[string]any{"first_name": "S"}), http.StatusForbidden)

	// 對方在組織以外有權限（全域角色）時，組織管理者不能修改、重設密碼或刪除（ADR 0026）。
	dave := e.user("dave", false)
	e.assign("Organization Member", dave, &e.orgA.ID)
	e.assign("Platform Auditor", dave, nil)
	dp := v1 + "users/" + id(dave.ID) + "/"
	want(t, e.do(&e.adminA, http.MethodPatch, dp, map[string]any{"password": "stolen"}), http.StatusForbidden)
	want(t, e.do(&e.adminA, http.MethodDelete, dp, nil), http.StatusForbidden)
	if _, err := e.ids.Authenticate(t.Context(), "dave", "stolen"); err == nil {
		t.Error("adminA reset the password of a platform auditor")
	}
	want(t, e.do(&e.super, http.MethodPatch, dp, map[string]any{"first_name": "D"}), http.StatusOK)

	// 刪除：不能刪除自己。
	m = want(t, e.do(&e.memberA, http.MethodDelete, me, nil), http.StatusForbidden)
	if m["detail"] != "You can't delete yourself" {
		t.Errorf("delete self = %v", m)
	}
	want(t, e.do(&e.adminA, http.MethodDelete, me, nil), http.StatusNoContent)

	// me/：只有目前的使用者。
	m = want(t, e.do(&e.auditor, http.MethodGet, v1+"me/", nil), http.StatusOK)
	if got := names(t, m, "username"); m["count"].(float64) != 1 || !reflect.DeepEqual(got, []string{"auditor"}) {
		t.Errorf("me = %v", m)
	}
	want(t, e.do(nil, http.MethodGet, v1+"me/", nil), http.StatusUnauthorized)
}

// TestUserFieldErrorOrder 對照 DRF 的 Serializer.to_internal_value：欄位依序驗證，欄位本身的錯誤
// 先累積，validate_<field> 的 PermissionDenied 立即回 403（不論其他欄位是否有錯）；欄位本身
// 不合法時不呼叫 validate_<field>。欄位順序為 username、email、…、is_superuser（#45）。
func TestUserFieldErrorOrder(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("x", 151)
	self := v1 + "users/" + id(e.memberA.ID) + "/"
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
		{"email 403 先於其他欄位的錯誤", &e.memberA, http.MethodPatch, self,
			map[string]any{"email": "m2@example.com", "first_name": long}, http.StatusForbidden, "Email updates are restricted to administrators.", nil},
		{"username 403 先於 is_superuser 403", &e.memberA, http.MethodPatch, self,
			map[string]any{"is_superuser": true, "username": "m2"}, http.StatusForbidden, "Username updates are restricted to administrators.", nil},
		{"username 格式錯誤時不檢查 username 的權限", &e.memberA, http.MethodPatch, self,
			map[string]any{"username": "bad name!"}, http.StatusBadRequest, "", []string{"username"}},
		{"email 格式錯誤時改由 is_superuser 回 403", &e.memberA, http.MethodPatch, self,
			map[string]any{"email": "nope", "is_superuser": true}, http.StatusForbidden, denied, nil},
		{"username 格式錯誤時仍檢查 email 的權限", &e.memberA, http.MethodPatch, self,
			map[string]any{"username": "bad name!", "email": "m2@example.com"}, http.StatusForbidden, "Email updates are restricted to administrators.", nil},
		{"is_superuser 403 先於其他欄位的錯誤", &e.memberA, http.MethodPatch, self,
			map[string]any{"is_superuser": true, "last_name": long}, http.StatusForbidden, denied, nil},
		{"PUT 缺少 username 時 is_superuser 403 優先", &e.memberA, http.MethodPut, self,
			map[string]any{"is_superuser": true}, http.StatusForbidden, denied, nil},
		{"建立：is_superuser 403 先於格式錯誤", &e.adminA, http.MethodPost, v1 + "users/",
			map[string]any{"username": "bad name!", "is_superuser": true}, http.StatusForbidden, denied, nil},
		{"格式錯誤與其他欄位錯誤一起回傳", &e.adminA, http.MethodPatch, self,
			map[string]any{"email": "nope", "first_name": long}, http.StatusBadRequest, "", []string{"email", "first_name"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := want(t, e.do(tc.actor, tc.method, tc.path, tc.body), tc.status)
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
	got, err := e.ids.GetUser(t.Context(), e.memberA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Username != "memberA" || got.Email != "" || got.FirstName != "" || got.LastName != "" || got.IsSuperuser {
		t.Errorf("memberA changed: %+v", got)
	}
}

// login 以 gateway 的 login/ 登入，回傳 Cookie header。
func (e *env) login(u identity.User) string {
	e.t.Helper()
	want(e.t, e.do(nil, http.MethodGet, v1+"login/", nil), http.StatusOK)
	req := httptest.NewRequestWithContext(e.t.Context(), http.MethodPost, v1+"login/",
		strings.NewReader(url.Values{"username": {u.Username}, "password": {pw}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		e.t.Fatalf("login status = %d, body = %s", rec.Code, rec.Body)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.CookieName {
			return "Cookie: " + c.Name + "=" + c.Value
		}
	}
	e.t.Fatal("no session cookie")
	return ""
}

func TestSession(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	cookie := e.login(e.memberA)

	// 讓 session 接近過期；GET 不延長，POST 延長。
	if _, err := e.pool.Exec(ctx, "UPDATE sessions SET expires = now() + interval '100 seconds'"); err != nil {
		t.Fatal(err)
	}
	rec := e.do(nil, http.MethodGet, v1+"session/", nil, cookie)
	m := want(t, rec, http.StatusOK)
	if s := m["expires_in_seconds"].(float64); s < 90 || s > 100 || rec.Header().Get("Set-Cookie") != "" {
		t.Errorf("GET session = %v, Set-Cookie = %q", m, rec.Header().Get("Set-Cookie"))
	}
	rec = e.do(nil, http.MethodPost, v1+"session/", map[string]any{}, cookie)
	m = want(t, rec, http.StatusOK)
	if s := m["expires_in_seconds"].(float64); s < 1700 || rec.Header().Get("Set-Cookie") == "" {
		t.Errorf("POST session = %v, Set-Cookie = %q", m, rec.Header().Get("Set-Cookie"))
	}
	// 其他驗證方式沒有 session。
	want(t, e.do(&e.memberA, http.MethodGet, v1+"session/", nil), http.StatusNotFound)

	// 管理者修改他人的密碼：對方所有的 session 都刪除。
	erin := e.user("erin", false)
	e.assign("Organization Member", erin, &e.orgA.ID)
	s1, s2 := e.login(erin), e.login(erin)
	want(t, e.do(&e.adminA, http.MethodPatch, v1+"users/"+id(erin.ID)+"/", map[string]any{"password": "new"}), http.StatusOK)
	want(t, e.do(nil, http.MethodGet, v1+"me/", nil, s1), http.StatusUnauthorized)
	want(t, e.do(nil, http.MethodGet, v1+"me/", nil, s2), http.StatusUnauthorized)

	// 修改密碼：自己的 session 保留，其他的刪除。
	other := e.login(e.memberA)
	want(t, e.do(nil, http.MethodPatch, v1+"users/"+id(e.memberA.ID)+"/", map[string]any{"password": "new"}, cookie), http.StatusOK)
	want(t, e.do(nil, http.MethodGet, v1+"me/", nil, cookie), http.StatusOK)
	want(t, e.do(nil, http.MethodGet, v1+"me/", nil, other), http.StatusUnauthorized)

	// 登出。
	rec = e.do(nil, http.MethodPost, v1+"logout/", map[string]any{}, cookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("logout = %d", rec.Code)
	}
	want(t, e.do(nil, http.MethodGet, v1+"me/", nil, cookie), http.StatusUnauthorized)
}

// 修改密碼與刪除 session 在同一個交易中：刪除 session 失敗時整個 rollback，回 500。
func TestUserUpdateRollback(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	cookie := e.login(e.memberA)
	if _, err := e.pool.Exec(ctx, `CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected failure'; END $$;
		CREATE TRIGGER fail BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION fail()`); err != nil {
		t.Fatal(err)
	}
	path := v1 + "users/" + id(e.memberA.ID) + "/"
	want(t, e.do(&e.adminA, http.MethodPatch, path, map[string]any{"first_name": "X", "password": "new"}), http.StatusInternalServerError)
	if _, err := e.ids.Authenticate(ctx, "memberA", pw); err != nil {
		t.Errorf("password changed despite rollback: %v", err)
	}
	if u, err := e.ids.GetUser(ctx, e.memberA.ID); err != nil || u.FirstName != "" {
		t.Errorf("user = %+v, %v", u, err)
	}
	want(t, e.do(nil, http.MethodGet, v1+"me/", nil, cookie), http.StatusOK)
}

// waitForLockWaiters 等到有 n 個連線在等 FOR UPDATE／FOR SHARE 的鎖（identity.LockUser、ShareLockUser）。
func (e *env) waitForLockWaiters(n int) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var got int
		err := e.pool.QueryRow(e.t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			AND wait_event_type = 'Lock' AND query ~ 'FOR (UPDATE|SHARE)'`).Scan(&got)
		if err != nil {
			e.t.Fatal(err)
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%d requests waiting for the row lock, want %d", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// lockUsers 在另一個交易中鎖住使用者，回傳放開鎖的函式。
func (e *env) lockUsers(ids ...int64) (release func()) {
	e.t.Helper()
	ctx := e.t.Context()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = ANY ($1) FOR UPDATE", ids); err != nil {
		e.t.Fatal(err)
	}
	return func() {
		if err := tx.Commit(ctx); err != nil {
			e.t.Fatal(err)
		}
	}
}

// async 在背景送出請求。
func (e *env) async(u *identity.User, method, path string, body any, headers ...string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- e.do(u, method, path, body, headers...) }()
	return done
}

// await 等待 async 的結果；請求卡住時很快失敗，不等到 go test 的逾時。
func (e *env) await(done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	e.t.Helper()
	select {
	case rec := <-done:
		return rec
	case <-time.After(10 * time.Second):
		e.t.Fatal("request did not finish")
		return nil
	}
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
			actor: func(e *env) identity.User { return e.adminA },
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
			actor:  func(e *env) identity.User { return e.memberA },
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
			tx, err := e.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", e.memberA.ID); err != nil {
				t.Fatal(err)
			}
			for _, q := range tc.sql {
				if _, err := tx.Exec(ctx, q, actor.ID); err != nil {
					t.Fatal(err)
				}
			}
			done := e.async(&actor, http.MethodPatch, v1+"users/"+id(e.memberA.ID)+"/", tc.body)
			e.waitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			m := want(t, e.await(done), http.StatusForbidden)
			if tc.detail != "" && m["detail"] != tc.detail {
				t.Errorf("detail = %v, want %q", m["detail"], tc.detail)
			}
			u, err := e.ids.GetUser(ctx, e.memberA.ID)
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
			actor: func(e *env) identity.User { return e.adminA },
			sql:   "UPDATE users SET is_superuser = true WHERE id = $1",
			user:  func(e *env, _ identity.User) int64 { return e.memberA.ID },
		},
		{
			name:  "actor demoted",
			actor: func(e *env) identity.User { return e.user("super2", true) },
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
				tx, err := e.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, ch.sql, ch.user(e, actor)); err != nil {
					t.Fatal(err)
				}
				done := e.async(&actor, m.method, v1+"users/"+id(e.memberA.ID)+"/", m.body)
				e.waitForLockWaiters(1)
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				want(t, e.await(done), http.StatusForbidden)
				if _, err := e.ids.GetUser(ctx, e.memberA.ID); err != nil {
					t.Errorf("memberA: %v", err)
				}
				if _, err := e.ids.Authenticate(ctx, "memberA", "stolen"); err == nil {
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
			s2 := e.user("super2", true)
			e.assign("Organization Admin", s2, &e.orgA.ID)
			target := e.memberA
			if self {
				target = s2
			}
			tx, err := e.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "UPDATE users SET is_superuser = false WHERE id = $1", s2.ID); err != nil {
				t.Fatal(err)
			}
			done := e.async(&s2, http.MethodPatch, v1+"users/"+id(target.ID)+"/", map[string]any{"is_superuser": true})
			e.waitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			want(t, e.await(done), http.StatusForbidden)
			if u, err := e.ids.GetUser(ctx, target.ID); err != nil || u.IsSuperuser {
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
		{"delete", false, http.MethodDelete, func(e *env) string { return v1 + "users/" + id(e.memberA.ID) + "/" }, nil, "Invalid username/password."},
		{"create", false, http.MethodPost, func(*env) string { return v1 + "users/" }, map[string]any{"username": "x"}, "Invalid username/password."},
		{"update by session", true, http.MethodPatch, func(e *env) string { return v1 + "users/" + id(e.memberA.ID) + "/" }, map[string]any{"first_name": "X"}, "Authentication credentials were not provided."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := t.Context()
			admin2 := e.user("admin2", false)
			e.assign("Organization Admin", admin2, &e.orgA.ID)
			u, headers := &admin2, []string(nil)
			if tt.session {
				u, headers = nil, []string{e.login(admin2)}
			}
			tx, err := e.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "DELETE FROM users WHERE id = $1", admin2.ID); err != nil {
				t.Fatal(err)
			}
			done := e.async(u, tt.method, tt.path(e), tt.body, headers...)
			e.waitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			rec := e.await(done)
			m := want(t, rec, http.StatusUnauthorized)
			if rec.Header().Get("WWW-Authenticate") != "Session" || m["detail"] != tt.detail {
				t.Errorf("WWW-Authenticate = %q, detail = %v", rec.Header().Get("WWW-Authenticate"), m["detail"])
			}
			if _, err := e.ids.GetUser(ctx, e.memberA.ID); err != nil {
				t.Errorf("memberA: %v", err)
			}
			var n int
			if err := e.pool.QueryRow(ctx, "SELECT count(*) FROM users WHERE username = 'x'").Scan(&n); err != nil || n != 0 {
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
	s2 := e.user("super2", true)
	e.assign("Organization Admin", s2, &e.orgA.ID)
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "UPDATE users SET is_superuser = false WHERE id = $1", s2.ID); err != nil {
		t.Fatal(err)
	}
	done := e.async(&s2, http.MethodPost, v1+"users/", map[string]any{"username": "x", "password": "p", "is_superuser": true})
	e.waitForLockWaiters(1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	want(t, e.await(done), http.StatusForbidden)
	if _, err := e.ids.Authenticate(ctx, "x", "p"); err == nil {
		t.Error("a demoted superuser created a superuser")
	}
	want(t, e.do(&s2, http.MethodPost, v1+"users/", map[string]any{"username": "y"}), http.StatusCreated)
}

// 交易中不向連線池要連線：連線池只有 2 條、2 個請求都在交易中等同一個使用者的鎖時，
// 拿到鎖的請求要能完成，不會因為等不到連線而卡住。
func TestUserUpdateDoesNotNeedPoolInTx(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(e.url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 2
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(small.Close)
	e.h = e.handler(small)

	release := e.lockUsers(e.memberA.ID)
	path := v1 + "users/" + id(e.memberA.ID) + "/"
	a := e.async(&e.adminA, http.MethodPatch, path, map[string]any{"first_name": "A"})
	b := e.async(&e.adminA, http.MethodPatch, path, map[string]any{"first_name": "B"})
	e.waitForLockWaiters(2)
	release()
	want(t, e.await(a), http.StatusOK)
	want(t, e.await(b), http.StatusOK)
}

// 兩個管理者同時互相修改：寫入 modified_by 時外鍵檢查要鎖住 actor，target 與 actor 依 id 的
// 順序一起鎖住，不會 deadlock（否則其中一個請求在 deadlock_timeout 後回 500）。
func TestMutualUserUpdateNoDeadlock(t *testing.T) {
	e := newEnv(t)
	admin2 := e.user("admin2", false)
	e.assign("Organization Admin", admin2, &e.orgA.ID)
	release := e.lockUsers(e.adminA.ID, admin2.ID)
	a := e.async(&e.adminA, http.MethodPatch, v1+"users/"+id(admin2.ID)+"/", map[string]any{"first_name": "A"})
	b := e.async(&admin2, http.MethodPatch, v1+"users/"+id(e.adminA.ID)+"/", map[string]any{"first_name": "B"})
	e.waitForLockWaiters(2)
	release()
	want(t, e.await(a), http.StatusOK)
	want(t, e.await(b), http.StatusOK)
}
