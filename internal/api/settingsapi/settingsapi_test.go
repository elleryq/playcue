package settingsapi_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/api/settingsapi"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
)

type obj = map[string]any

var prefixes = []string{"/api/v2/", "/api/controller/v2/", "/api/gateway/v1/"}

// keys 依輸出的順序回傳 JSON 物件的 key。
func keys(t *testing.T, body []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	var out []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, k.(string))
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func get(e *apitest.Env, path string) obj {
	e.T.Helper()
	return apitest.Want(e.T, e.Do(&e.Super, http.MethodGet, path, nil), http.StatusOK)
}

func TestCategoriesAndValues(t *testing.T) {
	e := apitest.New(t)
	for _, prefix := range prefixes {
		var slugs []string
		m := get(e, prefix+"settings/")
		for _, c := range m["results"].([]any) {
			slug := c.(obj)["slug"].(string)
			slugs = append(slugs, slug)
			if u := c.(obj)["url"]; u != prefix+"settings/"+slug+"/" {
				t.Errorf("url = %v", u)
			}
		}
		if want := []string{"all", "authentication", "changed", "jobs", "system"}; !slices.Equal(slugs, want) || m["count"] != 5.0 {
			t.Errorf("%s: categories = %v (count %v)", prefix, slugs, m["count"])
		}
		page := get(e, prefix+"settings/?page_size=2&page=3")
		if len(page["results"].([]any)) != 1 || page["next"] != nil || page["previous"] == nil {
			t.Errorf("last page = %v", page)
		}
		if rec := e.Do(&e.Super, http.MethodGet, prefix+"settings/?page=2", nil); rec.Code != http.StatusNotFound {
			t.Errorf("page out of range = %d", rec.Code)
		}

		var want []string
		for _, d := range settings.NewDefaultRegistry().Definitions("") {
			want = append(want, d.Key)
		}
		rec := e.Do(&e.Super, http.MethodGet, prefix+"settings/all/", nil)
		if got := keys(t, rec.Body.Bytes()); !slices.Equal(got, want) {
			t.Errorf("%s: all = %v", prefix, got)
		}
		if got := get(e, prefix+"settings/jobs/"); got["MAX_CONCURRENT_JOBS"] != 10.0 || got["SESSION_COOKIE_AGE"] != nil {
			t.Errorf("jobs = %v", got)
		}
		// INSTALL_UUID 由 migration 寫入，不算修改過。
		if got := get(e, prefix+"settings/changed/"); len(got) != 0 {
			t.Errorf("changed = %v", got)
		}
		if _, ok := get(e, prefix)["settings"]; !ok {
			t.Errorf("%s does not list settings", prefix)
		}
	}
}

func TestPermissions(t *testing.T) {
	e := apitest.New(t)
	read := e.User("reader", true)
	_, token, err := auth.NewTokens(e.Pool, e.Settings).Create(t.Context(), &auth.Identity{User: read}, auth.ScopeRead, "")
	if err != nil {
		t.Fatal(err)
	}
	body := obj{"MAX_CONCURRENT_JOBS": 5}
	for _, prefix := range prefixes {
		all := prefix + "settings/all/"
		for _, c := range []struct {
			u                    *identity.User
			list                 any // 分類的數量
			get, write, notExist int
		}{
			{&e.Super, 5.0, 200, 200, 404},
			{&e.Auditor, 5.0, 200, 403, 404},
			{&e.AdminA, 0.0, 403, 403, 404},
			{&e.Outsider, 0.0, 403, 403, 404},
			{nil, nil, 401, 401, 401},
		} {
			name := "anonymous"
			if c.u != nil {
				name = c.u.Username
				if n := apitest.Want(t, e.Do(c.u, http.MethodGet, prefix+"settings/", nil), 200)["count"]; n != c.list {
					t.Errorf("%s %s: categories = %v, want %v", prefix, name, n, c.list)
				}
			}
			check := func(method, path string, body any, want int) {
				t.Helper()
				if rec := e.Do(c.u, method, path, body); rec.Code != want {
					t.Errorf("%s: %s %s = %d %s, want %d", name, method, path, rec.Code, rec.Body, want)
				}
			}
			check(http.MethodGet, all, nil, c.get)
			check(http.MethodPut, all, body, c.write)
			check(http.MethodPatch, all, body, c.write)
			// 沒有權限時不檢查內容。
			if c.write == http.StatusForbidden {
				check(http.MethodPatch, all, obj{"NOPE": 1}, http.StatusForbidden)
			}
			reset := c.write
			if reset == http.StatusOK {
				reset = http.StatusNoContent
			}
			check(http.MethodDelete, all, nil, reset)
			check(http.MethodGet, prefix+"settings/nope/", nil, c.notExist)
		}
		if rec := e.Do(nil, http.MethodPatch, all, body, "Authorization: Bearer "+token); rec.Code != http.StatusForbidden {
			t.Errorf("read token = %d", rec.Code)
		}
	}
}

func TestUpdateAndReset(t *testing.T) {
	e := apitest.New(t)
	for _, prefix := range prefixes {
		all, changed := prefix+"settings/all/", prefix+"settings/changed/"
		// DRF 的型別轉換；PUT 沒有送出的不變。
		m := apitest.Want(t, e.Do(&e.Super, http.MethodPatch, prefix+"settings/authentication/", obj{"SESSION_COOKIE_AGE": "600", "AUTH_BASIC_ENABLED": "yes"}), 200)
		if m["SESSION_COOKIE_AGE"] != 600.0 || m["AUTH_BASIC_ENABLED"] != true || m["MAX_CONCURRENT_JOBS"] != nil {
			t.Errorf("updated = %v", m)
		}
		apitest.Want(t, e.Do(&e.Super, http.MethodPut, all, obj{"MAX_CONCURRENT_JOBS": 7}), 200)
		if got, want := get(e, changed), (obj{"SESSION_COOKIE_AGE": 600.0, "MAX_CONCURRENT_JOBS": 7.0}); !reflect.DeepEqual(got, want) {
			t.Errorf("changed = %v, want %v", got, want)
		}
		// GET 的內容可以原樣送回：唯讀的忽略，其他沒有改變。
		before := get(e, all)
		if after := apitest.Want(t, e.Do(&e.Super, http.MethodPut, all, before), 200); !reflect.DeepEqual(before, after) {
			t.Errorf("round trip: %v, want %v", after, before)
		}
		if got := get(e, changed); len(got) != 2 {
			t.Errorf("changed after round trip = %v", got)
		}
		// 只恢復這個分類。
		if rec := e.Do(&e.Super, http.MethodDelete, prefix+"settings/jobs/", nil); rec.Code != http.StatusNoContent {
			t.Errorf("reset = %d %s", rec.Code, rec.Body)
		}
		if got := get(e, changed); len(got) != 1 || got["SESSION_COOKIE_AGE"] != 600.0 {
			t.Errorf("changed after reset = %v", got)
		}
		if rec := e.Do(&e.Super, http.MethodDelete, changed, nil); rec.Code != http.StatusNoContent {
			t.Errorf("reset changed = %d", rec.Code)
		}
		if after := get(e, all); after["SESSION_COOKIE_AGE"] != 1800.0 || after["INSTALL_UUID"] != before["INSTALL_UUID"] || after["INSTALL_UUID"] == nil {
			t.Errorf("after reset = %v", after)
		}
	}
}

func TestValidation(t *testing.T) {
	e := apitest.New(t)
	for _, prefix := range prefixes {
		m := apitest.Want(t, e.Do(&e.Super, http.MethodPatch, prefix+"settings/all/", obj{
			"MAX_CONCURRENT_JOBS": 0, "SESSION_COOKIE_AGE": "x", "AUTH_BASIC_ENABLED": nil, "CSRF_TRUSTED_ORIGINS": "https://a",
			"OAUTH2_PROVIDER": []int{1}, "NOPE": 1, "SESSIONS_PER_USER": 3,
		}), http.StatusBadRequest)
		want := obj{
			"MAX_CONCURRENT_JOBS":  []any{"Ensure this value is greater than or equal to 1."},
			"SESSION_COOKIE_AGE":   []any{"A valid integer is required."},
			"AUTH_BASIC_ENABLED":   []any{"This field may not be null."},
			"CSRF_TRUSTED_ORIGINS": []any{"Expected a list of strings."},
			"OAUTH2_PROVIDER":      []any{"Expected a dictionary of items."},
			"NOPE":                 []any{"This setting does not exist in this category."},
		}
		if !reflect.DeepEqual(m, want) {
			t.Errorf("errors = %v", m)
		}
		// 其他分類的設定也是錯誤。
		if rec := e.Do(&e.Super, http.MethodPatch, prefix+"settings/jobs/", obj{"SESSION_COOKIE_AGE": 600}); rec.Code != http.StatusBadRequest {
			t.Errorf("setting of another category = %d", rec.Code)
		}
		if got := get(e, prefix+"settings/changed/"); len(got) != 0 {
			t.Errorf("invalid request changed %v", got)
		}
	}
}

// 設定 DEFAULT_EXECUTION_ENVIRONMENT 時，它必須存在。
func TestDefaultExecutionEnvironment(t *testing.T) {
	e := apitest.New(t)
	const key = settings.DefaultExecutionEnvironment
	for _, prefix := range prefixes {
		var id int64
		if err := e.Pool.QueryRow(t.Context(), "INSERT INTO execution_environments (name, image) VALUES ($1, 'example.com/ee') RETURNING id", prefix).Scan(&id); err != nil {
			t.Fatal(err)
		}
		path := prefix + "settings/system/"
		patch := func(v any, code int) obj {
			t.Helper()
			return apitest.Want(t, e.Do(&e.Super, http.MethodPatch, path, obj{key: v}), code)
		}
		if got := patch(id, http.StatusOK)[key]; got != float64(id) {
			t.Errorf("%s: value = %v, want %d", prefix, got, id)
		}
		if got := patch(nil, http.StatusOK)[key]; got != nil {
			t.Errorf("%s: cleared value = %v", prefix, got)
		}
		if got, want := patch("9999", http.StatusBadRequest), (obj{key: []any{`Invalid pk "9999" - object does not exist.`}}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: errors = %v", prefix, got)
		}
		// 格式不正確時只有一個錯誤；不存在時與其他設定的錯誤一起回傳。
		if got := patch(0, http.StatusBadRequest)[key]; !reflect.DeepEqual(got, []any{"Ensure this value is greater than or equal to 1."}) {
			t.Errorf("%s: errors = %v", prefix, got)
		}
		m := apitest.Want(t, e.Do(&e.Super, http.MethodPatch, prefix+"settings/all/", obj{key: 9999, "MAX_CONCURRENT_JOBS": 0}), http.StatusBadRequest)
		if len(m) != 2 {
			t.Errorf("%s: errors = %v", prefix, m)
		}
		// 設定之後刪除的，原樣送回時不擋住其他設定的修改。
		patch(id, http.StatusOK)
		if _, err := e.Pool.Exec(t.Context(), "DELETE FROM execution_environments WHERE id = $1", id); err != nil {
			t.Fatal(err)
		}
		m = apitest.Want(t, e.Do(&e.Super, http.MethodPut, prefix+"settings/all/", obj{key: id, "MAX_CONCURRENT_JOBS": 7}), http.StatusOK)
		if m[key] != float64(id) || m["MAX_CONCURRENT_JOBS"] != 7.0 {
			t.Errorf("%s: values = %v, %v", prefix, m[key], m["MAX_CONCURRENT_JOBS"])
		}
		if rec := e.Do(&e.Super, http.MethodDelete, prefix+"settings/all/", nil); rec.Code != http.StatusNoContent {
			t.Errorf("%s: reset = %d", prefix, rec.Code)
		}
	}
}

func TestOptions(t *testing.T) {
	e := apitest.New(t)
	options := func(u identity.User, path string) obj {
		t.Helper()
		m := apitest.Want(t, e.Do(&u, http.MethodOptions, path, nil), http.StatusOK)
		a, _ := m["actions"].(obj)
		return a
	}
	a := options(e.Super, "/api/v2/settings/authentication/")
	want := obj{
		"type": "integer", "required": false, "hidden": false, "read_only": false, "label": "Idle Time Force Log Out",
		"help_text": "Number of seconds that a user is inactive before they will need to login again.",
		"min_value": 60.0, "max_value": 3e10, "category": "Authentication", "category_slug": "authentication", "default": 1800.0,
	}
	if got := a["PUT"].(obj)["SESSION_COOKIE_AGE"]; !reflect.DeepEqual(got, want) {
		t.Errorf("PUT field = %v", got)
	}
	if a["GET"].(obj)["SESSION_COOKIE_AGE"] == nil {
		t.Errorf("GET fields = %v", a["GET"])
	}
	a = options(e.Super, "/api/v2/settings/system/")
	if a["PUT"].(obj)["INSTALL_UUID"] != nil || a["GET"].(obj)["INSTALL_UUID"] == nil {
		t.Error("read-only setting is listed incorrectly")
	}
	if a := options(e.Auditor, "/api/v2/settings/all/"); a["PUT"] != nil || a["GET"] == nil {
		t.Errorf("auditor actions = %v", a)
	}
	if a := options(e.Super, "/api/gateway/v1/settings/all/"); len(a) != 1 || a["PUT"] == nil {
		t.Errorf("gateway actions = %v", a)
	}
	if a := options(e.Auditor, "/api/gateway/v1/settings/all/"); a != nil {
		t.Errorf("gateway auditor actions = %v", a)
	}
	if rec := e.Do(&e.Outsider, http.MethodOptions, "/api/v2/settings/all/", nil); rec.Code != http.StatusForbidden {
		t.Errorf("outsider = %d", rec.Code)
	}
}

func TestActivity(t *testing.T) {
	e := apitest.New(t)
	const path = "/api/v2/settings/all/"
	apitest.Want(t, e.Do(&e.Super, http.MethodPatch, path, obj{"SESSION_COOKIE_AGE": 600, "SESSIONS_PER_USER": -1}), 200)
	if rec := e.Do(&e.Super, http.MethodDelete, path, nil); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	entries := func(u identity.User, path string) []any {
		t.Helper()
		return apitest.Want(t, e.Do(&u, http.MethodGet, path, nil), 200)["results"].([]any)
	}
	const list = "/api/v2/activity_stream/?setting=SESSION_COOKIE_AGE"
	for _, u := range []identity.User{e.Super, e.Auditor} {
		got := entries(u, list)
		if len(got) != 2 {
			t.Fatalf("%s: entries = %v", u.Username, got)
		}
		for i, want := range [][]any{{1800.0, 600.0}, {600.0, 1800.0}} {
			m := got[i].(obj)
			if m["operation"] != "update" || m["object1"] != "setting" || !reflect.DeepEqual(m["changes"], obj{"SESSION_COOKIE_AGE": want}) {
				t.Errorf("entry = %v", m)
			}
			if s := m["summary_fields"].(obj)["setting"]; !reflect.DeepEqual(s, []any{obj{"name": "SESSION_COOKIE_AGE", "category": "authentication"}}) {
				t.Errorf("summary = %v", s)
			}
			if r := m["related"].(obj)["setting"]; r != "/api/v2/settings/authentication/" {
				t.Errorf("related = %v", r)
			}
		}
	}
	for _, u := range []identity.User{e.AdminA, e.Outsider} {
		if got := entries(u, "/api/v2/activity_stream/?object1=setting"); len(got) != 0 {
			t.Errorf("%s sees %v", u.Username, got)
		}
	}
	got := entries(e.Super, "/api/gateway/v1/activitystream/?content_type=shared.setting")
	if len(got) != 2 {
		t.Fatalf("gateway entries = %v", got)
	}
	if c := got[0].(obj)["changes"].(obj)["changed_fields"]; !reflect.DeepEqual(c, obj{"SESSION_COOKIE_AGE": []any{600.0, 1800.0}}) {
		t.Errorf("gateway changes = %v", c)
	}
}

// 驗證之後、寫入之前失去 superuser 的人不能修改設定。
func TestActorIsRechecked(t *testing.T) {
	e := apitest.New(t)
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		admin := e.User("admin"+method, true)
		tx, err := e.Pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), "UPDATE users SET is_superuser = false WHERE id = $1", admin.ID); err != nil {
			t.Fatal(err)
		}
		done := e.Async(&admin, method, "/api/v2/settings/all/", obj{"MAX_CONCURRENT_JOBS": 5})
		e.WaitForLockWaiters(1)
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if rec := e.Await(done); rec.Code != http.StatusForbidden {
			t.Errorf("%s = %d %s", method, rec.Code, rec.Body)
		}
	}
	if got := get(e, "/api/v2/settings/changed/"); len(got) != 0 {
		t.Errorf("changed = %v", got)
	}
}

// 資料庫中的值不合格時顯示原本的內容，原樣送回不會改成預設值；較新的版本寫入的內容也可以原樣送回。
func TestRoundTripKeepsStoredValues(t *testing.T) {
	e := apitest.New(t)
	if _, err := e.Pool.Exec(t.Context(), `INSERT INTO settings (key, value) VALUES
		('ACTIVITY_STREAM_RETENTION_DAYS', '99999'),
		('OAUTH2_PROVIDER', '{"ACCESS_TOKEN_EXPIRE_SECONDS": 3600, "FUTURE": 1}'),
		('MAX_CONCURRENT_JOBS', '0')`); err != nil {
		t.Fatal(err)
	}
	stored := func() (s string) {
		t.Helper()
		if err := e.Pool.QueryRow(t.Context(), "SELECT string_agg(key || value::text, ' ' ORDER BY key) FROM settings").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const all = "/api/v2/settings/all/"
	before, m := stored(), get(e, all)
	// MAX_CONCURRENT_JOBS 不合格時實際使用預設值。
	if m["ACTIVITY_STREAM_RETENTION_DAYS"] != 99999.0 || m["MAX_CONCURRENT_JOBS"] != 10.0 {
		t.Errorf("values = %v", m)
	}
	apitest.Want(t, e.Do(&e.Super, http.MethodPut, all, m), http.StatusOK)
	if after := stored(); after != before {
		t.Errorf("round trip changed\n%s\nto\n%s", before, after)
	}
	// 可以修正，改為預設值時不再列為修改過的。
	apitest.Want(t, e.Do(&e.Super, http.MethodPatch, all, obj{"ACTIVITY_STREAM_RETENTION_DAYS": 365}), http.StatusOK)
	if got := get(e, "/api/v2/settings/changed/"); got["ACTIVITY_STREAM_RETENTION_DAYS"] != nil || got["OAUTH2_PROVIDER"] == nil {
		t.Errorf("changed = %v", got)
	}
}

// 內建的設定還沒有加密的，以另外的註冊表檢查明文不會出現在回應、log、稽核紀錄與資料庫。
func TestEncryptedSetting(t *testing.T) {
	e := apitest.New(t)
	k, err := secret.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	reg := settings.NewDefaultRegistry()
	reg.MustRegister(settings.Definition{Key: "BIND_PASSWORD", Category: settings.CategorySystem, Type: settings.String, Default: "", Encrypted: true})
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	st := settings.NewStore(reg, e.Pool, k, logger)
	mux := http.NewServeMux()
	api := resource.ControllerAPI(logger)
	ops := &identityapi.Service{DB: e.Pool, Users: e.IDs, RBAC: e.RBAC}
	(&settingsapi.Server{API: api, Ops: ops, Settings: st}).Register(mux, "/x/")
	do := func(method string, body any, code int) obj {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), method, "/x/settings/all/", bytes.NewReader(apitest.MustJSON(t, body)))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r.WithContext(auth.NewContext(r.Context(), auth.State{Identity: &auth.Identity{User: e.Super}})))
		if strings.Contains(rec.Body.String(), "s3cret") {
			t.Errorf("%s returns the plain value: %s", method, rec.Body)
		}
		return apitest.Want(t, rec, code)
	}
	const ok = http.StatusOK
	if v := do(http.MethodGet, nil, ok)["BIND_PASSWORD"]; v != "" {
		t.Errorf("empty value = %v", v)
	}
	const plain = " s3cret "
	if v := do(http.MethodPatch, obj{"BIND_PASSWORD": plain}, ok)["BIND_PASSWORD"]; v != secret.Placeholder {
		t.Errorf("value = %v", v)
	}
	// 送回 $encrypted$ 或相同的值都不改變。
	do(http.MethodPut, obj{"BIND_PASSWORD": secret.Placeholder}, ok)
	do(http.MethodPut, obj{"BIND_PASSWORD": plain}, ok)
	do(http.MethodPut, obj{"BIND_PASSWORD": []string{plain}}, http.StatusBadRequest)
	do(http.MethodPut, obj{"BIND_PASSWORD": plain + "\x00"}, http.StatusBadRequest)
	if v, err := st.String(t.Context(), "BIND_PASSWORD"); err != nil || v != plain {
		t.Errorf("stored value is wrong (err %v)", err)
	}
	var changes []string
	rows, err := e.Pool.Query(t.Context(), "SELECT changes::text FROM activity_stream WHERE object_name = 'BIND_PASSWORD'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		changes = append(changes, s)
	}
	if want := []string{`{"BIND_PASSWORD": ["", "$encrypted$"]}`}; !slices.Equal(changes, want) {
		t.Errorf("activity = %q", changes)
	}
	// 無法解密時仍能讀取、送回 $encrypted$ 與清除。
	if _, err := e.Pool.Exec(t.Context(), `UPDATE settings SET value = '"enc:v1:bad:s3cret"' WHERE key = 'BIND_PASSWORD'`); err != nil {
		t.Fatal(err)
	}
	if v := do(http.MethodPut, obj{"BIND_PASSWORD": secret.Placeholder}, ok)["BIND_PASSWORD"]; v != secret.Placeholder {
		t.Errorf("undecryptable value = %v", v)
	}
	if v := do(http.MethodPut, obj{"BIND_PASSWORD": ""}, ok)["BIND_PASSWORD"]; v != "" {
		t.Errorf("cleared value = %v", v)
	}
	if strings.Contains(log.String(), "s3cret") {
		t.Errorf("log leaks the value: %s", log.String())
	}
}
