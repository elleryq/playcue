package tokenapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
)

type (
	env = apitest.Env
	obj = map[string]any
)

var (
	want = apitest.Want
	id   = apitest.ID
	keys = apitest.Keys
)

const (
	v2 = "/api/v2/"
	v1 = "/api/gateway/v1/"
)

// create 替 u 建立 token，回傳回應的內容。
func create(t *testing.T, e *env, u identity.User, prefix string, body obj) obj {
	t.Helper()
	return want(t, e.Do(&u, http.MethodPost, prefix+"tokens/", body), http.StatusCreated)
}

func bearer(m obj) string { return "Authorization: Bearer " + m["token"].(string) }

// ids 是列表中的 id。
func ids(m obj) []float64 {
	out := []float64{}
	for _, r := range m["results"].([]any) {
		out = append(out, r.(obj)["id"].(float64))
	}
	return out
}

func TestRepresentation(t *testing.T) {
	for _, c := range []struct {
		prefix, censored string
		keys             []string
		related          []string
	}{
		{v2, "************", []string{"id", "type", "url", "related", "summary_fields", "created", "modified",
			"description", "user", "token", "refresh_token", "application", "expires", "scope"}, []string{"user"}},
		{v1, "$encrypted$", []string{"id", "url", "related", "summary_fields", "created", "created_by", "modified", "modified_by",
			"expires", "user", "application", "description", "last_used", "scope", "token", "refresh_token"},
			[]string{"created_by", "modified_by", "user"}},
	} {
		t.Run(c.prefix, func(t *testing.T) {
			e := apitest.New(t)
			// awx.awx 取得 token 時送出的內容。
			rec := e.Do(&e.MemberA, http.MethodPost, c.prefix+"tokens/", obj{"description": "d", "application": nil, "scope": "write"})
			m := want(t, rec, http.StatusCreated)
			if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, c.keys) {
				t.Errorf("keys = %v", got)
			}
			url := c.prefix + "tokens/" + id(int64(m["id"].(float64))) + "/"
			if m["url"] != url || rec.Header().Get("Location") != url {
				t.Errorf("url = %v, Location = %q", m["url"], rec.Header().Get("Location"))
			}
			value := m["token"].(string)
			if !regexp.MustCompile(`^playcue_pat_[A-Z2-7]{26,}$`).MatchString(value) {
				t.Errorf("token has an unexpected format (%d characters)", len(value))
			}
			if m["user"] != float64(e.MemberA.ID) || m["application"] != nil || m["refresh_token"] != nil || m["scope"] != "write" {
				t.Errorf("token = %v", m)
			}
			if s := m["summary_fields"].(obj)["user"].(obj); s["username"] != "memberA" {
				t.Errorf("summary_fields = %v", s)
			}
			related := m["related"].(obj)
			if len(related) != len(c.related) || related["user"] != c.prefix+"users/"+id(e.MemberA.ID)+"/" {
				t.Errorf("related = %v", related)
			}

			// 之後的回應都不含 token 的值，資料庫也沒有。
			for _, r := range []struct {
				method, path string
				body         any
			}{
				{http.MethodGet, url, nil}, {http.MethodGet, c.prefix + "tokens/", nil}, {http.MethodPatch, url, obj{"description": "x"}},
				{http.MethodGet, c.prefix + "users/" + id(e.MemberA.ID) + "/tokens/", nil},
				{http.MethodGet, c.prefix + "users/" + id(e.MemberA.ID) + "/personal_tokens/", nil},
			} {
				body := e.Do(&e.MemberA, r.method, r.path, r.body).Body.String()
				if strings.Contains(body, value) || !strings.Contains(body, `"token":"`+c.censored+`"`) {
					t.Errorf("%s %s = %s", r.method, r.path, body)
				}
			}
			var stored string
			if err := e.Pool.QueryRow(t.Context(), "SELECT tokens::text FROM tokens").Scan(&stored); err != nil || strings.Contains(stored, value) {
				t.Errorf("the token value is stored, or %v", err)
			}
			u := want(t, e.Do(&e.MemberA, http.MethodGet, c.prefix+"users/"+id(e.MemberA.ID)+"/", nil), http.StatusOK)
			for _, k := range []string{"tokens", "personal_tokens"} {
				if u["related"].(obj)[k] != u["url"].(string)+k+"/" {
					t.Errorf("user related = %v", u["related"])
				}
			}
			if root := want(t, e.Do(nil, http.MethodGet, c.prefix, nil), http.StatusOK); root["tokens"] != c.prefix+"tokens/" {
				t.Errorf("root = %v", root)
			}
		})
	}
}

// 兩套 API 是同一份資料，token 在兩邊都能使用。
func TestBearer(t *testing.T) {
	e := apitest.New(t)
	tok := create(t, e, e.MemberA, v1, obj{})
	for _, path := range []string{v1 + "me/", v2 + "me/", "/api/controller/v2/me/"} {
		for _, scheme := range []string{"Bearer", "bearer"} {
			m := want(t, e.Do(nil, http.MethodGet, path, nil, "Authorization: "+scheme+" "+tok["token"].(string)), http.StatusOK)
			if u := m["results"].([]any)[0].(obj)["username"]; u != "memberA" {
				t.Errorf("%s: user = %v", path, u)
			}
		}
	}
	// 權限是使用者的權限。
	want(t, e.Do(nil, http.MethodPost, v2+"organizations/", obj{"name": "X"}, bearer(tok)), http.StatusForbidden)
	super := create(t, e, e.Super, v2, obj{})
	want(t, e.Do(nil, http.MethodPost, v2+"organizations/", obj{"name": "X"}, bearer(super), "Origin: https://evil.example"), http.StatusCreated)

	// 撤銷、過期與刪除使用者之後不能使用。
	invalid := func(name string, m obj) {
		t.Helper()
		rec := e.Do(nil, http.MethodGet, v1+"me/", nil, bearer(m))
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Invalid token.") {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	// 用自己的 token 撤銷自己（awx.awx 的 logout）。
	want(t, e.Do(nil, http.MethodDelete, tok["url"].(string), nil, bearer(tok)), http.StatusNoContent)
	invalid("revoked", tok)
	want(t, e.Do(&e.MemberA, http.MethodGet, tok["url"].(string), nil), http.StatusNotFound)

	tok = create(t, e, e.MemberA, v1, obj{})
	exec(t, e, "UPDATE tokens SET expires = now() WHERE id = $1", tok["id"])
	invalid("expired", tok)

	tok = create(t, e, e.MemberA, v1, obj{})
	want(t, e.Do(&e.Super, http.MethodDelete, v1+"users/"+id(e.MemberA.ID)+"/", nil), http.StatusNoContent)
	invalid("user deleted", tok)
}

func exec(t *testing.T, e *env, sql string, args ...any) {
	t.Helper()
	if _, err := e.Pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestBearerErrors(t *testing.T) {
	e := apitest.New(t)
	tok := create(t, e, e.Super, v2, obj{})["token"].(string)
	for _, c := range []struct{ header, detail string }{
		{"Bearer", "Invalid token header. No credentials provided."},
		{"Bearer " + tok + " x", "Invalid token header. Token string should not contain spaces."},
		{"Bearer x", "Invalid token."},
		{"Bearer " + strings.TrimPrefix(tok, auth.TokenPrefix), "Invalid token."},
		{"Bearer " + tok[:len(tok)-1] + "0", "Invalid token."},
		{"Bearer " + strings.ToLower(tok), "Invalid token."},
	} {
		// 匿名的端點也是：憑證錯誤不當作匿名。
		for _, path := range []string{v1 + "me/", v1} {
			rec := e.Do(nil, http.MethodGet, path, nil, "Authorization: "+c.header)
			if m := want(t, rec, http.StatusUnauthorized); m["detail"] != c.detail {
				t.Errorf("detail = %v, want %q", m["detail"], c.detail)
			}
		}
	}
	m := want(t, e.Do(nil, http.MethodGet, v2+"me/", nil, "Authorization: Bearer x"), http.StatusUnauthorized)
	if m["detail"] != "Invalid token. To establish a login session, visit /api/login/." {
		t.Errorf("detail = %v", m["detail"])
	}
}

func TestReadScope(t *testing.T) {
	e := apitest.New(t)
	read := create(t, e, e.Super, v2, obj{"scope": "read"})
	org := v2 + "organizations/" + id(e.OrgA.ID) + "/"
	for _, c := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, org, 200}, {http.MethodHead, org, 200}, {http.MethodOptions, org, 200},
		{http.MethodPost, v2 + "organizations/", 403}, {http.MethodPut, org, 403}, {http.MethodPatch, org, 403}, {http.MethodDelete, org, 403},
		{http.MethodPost, org + "users/", 403}, {http.MethodPost, v1 + "organizations/" + id(e.OrgA.ID) + "/users/associate/", 403},
		{http.MethodPost, v1 + "role_definitions/", 403}, {http.MethodDelete, v1 + "role_user_assignments/1/", 403},
		// 不能用 read 的 token 取得或升級成 write 的 token。
		{http.MethodPost, v2 + "tokens/", 403}, {http.MethodPost, v1 + "tokens/", 403}, {http.MethodPatch, read["url"].(string), 403},
		// 先於方法的檢查，同 DRF；匿名的端點不檢查。
		{http.MethodPost, v2 + "me/", 403}, {http.MethodPost, v2 + "ping/", 405},
	} {
		rec := e.Do(nil, c.method, c.path, obj{"name": "x"}, bearer(read))
		if rec.Code != c.status {
			t.Errorf("%s %s = %d, want %d: %s", c.method, c.path, rec.Code, c.status, rec.Body)
		}
	}
	// OPTIONS 不列出寫入的方法。
	write := create(t, e, e.Super, v2, obj{"scope": "read write"})
	for _, c := range []struct{ path, method string }{
		{v2 + "organizations/", "POST"}, {org, "PUT"}, {v1 + "organizations/", "POST"},
		{v2 + "organizations/" + id(e.OrgA.ID) + "/users/", "POST"}, {v1 + "organizations/" + id(e.OrgA.ID) + "/users/associate/", "POST"},
	} {
		for tok, listed := range map[string]bool{bearer(read): false, bearer(write): true} {
			m := want(t, e.Do(nil, http.MethodOptions, c.path, nil, tok), http.StatusOK)
			actions, _ := m["actions"].(obj)
			if (actions[c.method] != nil) != listed {
				t.Errorf("OPTIONS %s lists %s: %t, want %t", c.path, c.method, !listed, listed)
			}
		}
	}
	want(t, e.Do(nil, http.MethodPatch, org, obj{"description": "x"}, bearer(write)), http.StatusOK)
}

func TestInput(t *testing.T) {
	const badScope = `{"scope":["Must be a simple space-separated string with allowed scopes ['read', 'write']."]}`
	e := apitest.New(t)
	for _, c := range []struct {
		body           obj
		v2, v1         int
		v2Body, v1Body string
	}{
		{obj{"scope": "read write"}, 201, 201, "", ""},
		{obj{"scope": "openid"}, 400, 400, badScope, badScope},
		{obj{"scope": "read read"}, 400, 400, badScope, badScope},
		{obj{"scope": ""}, 400, 400, badScope, `{"scope":["This field may not be blank."]}`},
		{obj{"scope": nil}, 400, 400, `{"scope":["This field may not be null."]}`, `{"scope":["This field may not be null."]}`},
		{obj{"description": nil}, 201, 400, "", `{"description":["This field may not be null."]}`},
		{obj{"application": 5}, 400, 400, `{"application":["Invalid pk \"5\" - object does not exist."]}`, `{"application":["Invalid pk \"5\" - object does not exist."]}`},
		// 唯讀的欄位忽略。
		{obj{"user": e.Super.ID, "token": "x", "expires": "2000-01-01T00:00:00Z"}, 201, 201, "", ""},
	} {
		for _, x := range []struct {
			prefix, body string
			status       int
		}{{v2, c.v2Body, c.v2}, {v1, c.v1Body, c.v1}} {
			rec := e.Do(&e.MemberA, http.MethodPost, x.prefix+"tokens/", c.body)
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != x.status || x.body != "" && got != x.body {
				t.Errorf("%s %v = %d %s", x.prefix, c.body, rec.Code, got)
			}
		}
	}
	m := want(t, e.Do(&e.Super, http.MethodGet, v1+"tokens/?user="+id(e.Super.ID), nil), http.StatusOK)
	if m["count"] != 0.0 {
		t.Errorf("a token was created for another user: %v", m)
	}
}

func TestUpdate(t *testing.T) {
	e := apitest.New(t)
	for _, c := range []struct {
		prefix, putDescription string
	}{{v2, ""}, {v1, "d"}} {
		tok := create(t, e, e.MemberA, c.prefix, obj{"description": "d", "scope": "read"})
		url := tok["url"].(string)
		// PUT 沒有 scope 時保留：不能把 read 變成 write。
		m := want(t, e.Do(&e.MemberA, http.MethodPut, url, obj{}), http.StatusOK)
		if m["scope"] != "read" || m["description"] != c.putDescription {
			t.Errorf("%s PUT = %v", c.prefix, m)
		}
		m = want(t, e.Do(&e.MemberA, http.MethodPatch, url, obj{"scope": "write", "user": e.Super.ID}), http.StatusOK)
		if m["scope"] != "write" || m["user"] != float64(e.MemberA.ID) || m["description"] != c.putDescription {
			t.Errorf("%s PATCH = %v", c.prefix, m)
		}
		// 修改 scope 立即生效。
		want(t, e.Do(&e.MemberA, http.MethodPatch, url, obj{"scope": "read"}), http.StatusOK)
		want(t, e.Do(nil, http.MethodPost, c.prefix+"tokens/", obj{}, bearer(tok)), http.StatusForbidden)
	}
}

func TestVisibility(t *testing.T) {
	e := apitest.New(t)
	mine := create(t, e, e.MemberA, v2, obj{"description": "mine"})
	other := create(t, e, e.AdminA, v2, obj{})
	all := []float64{mine["id"].(float64), other["id"].(float64)}
	for _, prefix := range []string{v2, v1} {
		url := prefix + "tokens/" + id(int64(all[0])) + "/"
		sub := prefix + "users/" + id(e.MemberA.ID) + "/"
		for _, c := range []struct {
			u                  identity.User
			list, sub          []float64
			get, patch, delete int
		}{
			{e.AdminA, all[1:], []float64{}, 404, 404, 404}, // 看得到使用者，看不到他的 token
			{e.Auditor, all, all[:1], 200, 403, 403},
			{e.Super, all, all[:1], 200, 200, 0},
			{e.MemberA, all[:1], all[:1], 200, 200, 0},
		} {
			got := ids(want(t, e.Do(&c.u, http.MethodGet, prefix+"tokens/", nil), http.StatusOK))
			if !reflect.DeepEqual(got, c.list) {
				t.Errorf("%s %s: tokens = %v, want %v", prefix, c.u.Username, got, c.list)
			}
			for _, p := range []string{"tokens/", "personal_tokens/"} {
				if got := ids(want(t, e.Do(&c.u, http.MethodGet, sub+p, nil), http.StatusOK)); !reflect.DeepEqual(got, c.sub) {
					t.Errorf("%s %s: %s = %v, want %v", prefix, c.u.Username, p, got, c.sub)
				}
			}
			want(t, e.Do(&c.u, http.MethodGet, url, nil), c.get)
			want(t, e.Do(&c.u, http.MethodPatch, url, obj{"description": "x"}), c.patch)
			if c.delete != 0 {
				want(t, e.Do(&c.u, http.MethodDelete, url, nil), c.delete)
			}
			if c.get == http.StatusOK {
				m := want(t, e.Do(&c.u, http.MethodOptions, url, nil), http.StatusOK)
				actions, _ := m["actions"].(obj)
				if (actions["PUT"] != nil) != (c.patch == http.StatusOK) {
					t.Errorf("%s %s: OPTIONS actions = %v", prefix, c.u.Username, actions)
				}
			}
		}
	}
	// awx.awx 以 id 篩選後刪除。
	m := want(t, e.Do(&e.Super, http.MethodGet, v2+"tokens/?id="+id(int64(all[0])), nil), http.StatusOK)
	if !reflect.DeepEqual(ids(m), all[:1]) {
		t.Errorf("filter = %v", m)
	}
	want(t, e.Do(&e.Super, http.MethodGet, v2+"tokens/?token__startswith=p", nil), http.StatusForbidden)
	want(t, e.Do(&e.Super, http.MethodDelete, v2+"tokens/"+id(int64(all[0]))+"/", nil), http.StatusNoContent)
}

// 只能替自己建立 token，superuser 也一樣。
func TestUserTokens(t *testing.T) {
	e := apitest.New(t)
	for _, path := range []string{"tokens/", "personal_tokens/"} {
		mine := v2 + "users/" + id(e.MemberA.ID) + "/" + path
		m := want(t, e.Do(&e.MemberA, http.MethodPost, mine, obj{"scope": "read"}), http.StatusCreated)
		if m["user"] != float64(e.MemberA.ID) || m["scope"] != "read" || !strings.HasPrefix(m["token"].(string), auth.TokenPrefix) {
			t.Errorf("%s: %v", path, m)
		}
		want(t, e.Do(&e.Super, http.MethodPost, mine, obj{}), http.StatusForbidden)
		want(t, e.Do(&e.Outsider, http.MethodPost, mine, obj{}), http.StatusNotFound)
		for u, listed := range map[*identity.User]bool{&e.MemberA: true, &e.Super: false} {
			o := want(t, e.Do(u, http.MethodOptions, mine, nil), http.StatusOK)
			if (o["actions"].(obj)["POST"] != nil) != listed {
				t.Errorf("%s %s: OPTIONS = %v", path, u.Username, o["actions"])
			}
		}
		// gateway 的是唯讀。
		want(t, e.Do(&e.MemberA, http.MethodPost, v1+"users/"+id(e.MemberA.ID)+"/"+path, obj{}), http.StatusMethodNotAllowed)
	}
	var n int
	if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM tokens WHERE user_id <> $1", e.MemberA.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("tokens of other users = %d, %v", n, err)
	}
}

func TestExpiry(t *testing.T) {
	e := apitest.New(t)
	expires := func() time.Duration {
		t.Helper()
		m := create(t, e, e.MemberA, v1, obj{})
		at, err := time.Parse(time.RFC3339, m["expires"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return time.Until(at)
	}
	// time.Duration 放不下 1000 年，以上限表示。
	if d := expires(); d < 290*365*24*time.Hour {
		t.Errorf("default expiry is in %v", d)
	}
	e.Setting("OAUTH2_PROVIDER", obj{"ACCESS_TOKEN_EXPIRE_SECONDS": 3600})
	if d := expires(); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("expires in %v", d)
	}
	// 之後的版本加入的 key 不影響讀取（滾動升級、回退）。
	exec(t, e, `UPDATE settings SET value = '{"ACCESS_TOKEN_EXPIRE_SECONDS": 3600, "REFRESH_TOKEN_EXPIRE_SECONDS": 60}' WHERE key = 'OAUTH2_PROVIDER'`)
	if d := expires(); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("with a key of a later version: expires in %v", d)
	}
	// 有效秒數不合格時不能建立，不退回預設的 1000 年。
	exec(t, e, `UPDATE settings SET value = '{"ACCESS_TOKEN_EXPIRE_SECONDS": 0}' WHERE key = 'OAUTH2_PROVIDER'`)
	want(t, e.Do(&e.MemberA, http.MethodPost, v1+"tokens/", obj{}), http.StatusInternalServerError)
	exec(t, e, `DELETE FROM settings WHERE key = 'OAUTH2_PROVIDER'`)
	for _, v := range []any{obj{}, obj{"ACCESS_TOKEN_EXPIRE_SECONDS": 0}, obj{"ACCESS_TOKEN_EXPIRE_SECONDS": 1.5},
		obj{"ACCESS_TOKEN_EXPIRE_SECONDS": "1"}, obj{"ACCESS_TOKEN_EXPIRE_SECONDS": 1e12}, obj{"ACCESS_TOKEN_EXPIRE_SECONDS": 60, "X": 1}} {
		if err := e.Settings.Set(t.Context(), map[string]json.RawMessage{"OAUTH2_PROVIDER": apitest.MustJSON(t, v)}); err == nil {
			t.Errorf("OAUTH2_PROVIDER accepts %v", v)
		}
	}
}

func TestLastUsedAndCleanup(t *testing.T) {
	e := apitest.New(t)
	tok := create(t, e, e.MemberA, v1, obj{})
	lastUsed := func() any {
		t.Helper()
		return want(t, e.Do(&e.MemberA, http.MethodGet, tok["url"].(string), nil), http.StatusOK)["last_used"]
	}
	use := func() { t.Helper(); want(t, e.Do(nil, http.MethodGet, v1+"me/", nil, bearer(tok)), http.StatusOK) }
	if got := lastUsed(); got != nil {
		t.Errorf("last_used before use = %v", got)
	}
	use()
	first := lastUsed()
	if first == nil {
		t.Fatal("last_used is not set")
	}
	use()
	if got := lastUsed(); got != first {
		t.Errorf("last_used changed within a minute: %v, %v", first, got)
	}
	exec(t, e, "UPDATE tokens SET last_used = now() - interval '2 minutes'")
	use()
	if got, _ := time.Parse(time.RFC3339, lastUsed().(string)); time.Since(got) > time.Minute {
		t.Errorf("last_used is not updated: %v", got)
	}

	expired := create(t, e, e.MemberA, v1, obj{})
	exec(t, e, "UPDATE tokens SET expires = now() WHERE id = $1", expired["id"])
	tokens := auth.NewTokens(e.Pool, e.Settings)
	if n, err := tokens.DeleteExpired(t.Context()); n != 1 || err != nil {
		t.Errorf("DeleteExpired = %d, %v", n, err)
	}
	use()
	// 使用者已經不存在時不是 500。
	if _, _, err := tokens.Create(t.Context(), &auth.Identity{User: identity.User{ID: 99999}}, "read", ""); err == nil || !strings.Contains(err.Error(), "actor") {
		t.Errorf("Create for a missing user: %v", err)
	}
}

// 管理者重設別人的密碼時撤銷他所有的 token；自己修改、沒有修改密碼或請求失敗時不撤銷。
func TestPasswordReset(t *testing.T) {
	for _, prefix := range []string{v2, v1} {
		t.Run(prefix, func(t *testing.T) {
			e := apitest.New(t)
			mine, other := create(t, e, e.MemberA, prefix, obj{}), create(t, e, e.Super, prefix, obj{})
			create(t, e, e.MemberA, prefix, obj{"scope": "read"})
			url := prefix + "users/" + id(e.MemberA.ID) + "/"
			status := func(m obj) int {
				return e.Do(nil, http.MethodGet, prefix+"me/", nil, bearer(m)).Code
			}
			for _, c := range []struct {
				u    identity.User
				body obj
				code int
			}{
				{e.MemberA, obj{"password": "Changed-pw-1"}, http.StatusOK},
				{e.Super, obj{"first_name": "x"}, http.StatusOK},
				{e.Super, obj{"password": "$encrypted$"}, http.StatusOK},
				{e.Super, obj{"password": "Changed-pw-2", "username": ""}, http.StatusBadRequest},
				{e.Auditor, obj{"password": "Changed-pw-2"}, http.StatusForbidden},
			} {
				if prefix == v1 && c.body["password"] == "$encrypted$" {
					continue // 只有 controller API 以它表示不修改
				}
				want(t, e.Do(&c.u, http.MethodPatch, url, c.body), c.code)
				if got := status(mine); got != http.StatusOK {
					t.Fatalf("%s %v: token = %d", c.u.Username, c.body, got)
				}
			}
			want(t, e.Do(&e.Super, http.MethodPatch, url, obj{"password": "Changed-pw-3"}), http.StatusOK)
			if got := status(mine); got != http.StatusUnauthorized {
				t.Errorf("token after a reset = %d", got)
			}
			if got := status(other); got != http.StatusOK {
				t.Errorf("token of the administrator = %d", got)
			}
			if got := ids(want(t, e.Do(&e.Super, http.MethodGet, url+"tokens/", nil), http.StatusOK)); len(got) != 0 {
				t.Errorf("tokens after a reset = %v", got)
			}
		})
	}
}

// 修改 token 時先鎖住使用者：等待使用者的鎖時不能已經鎖住 token，否則會與重設密碼的交易 deadlock。
func TestUpdateLockOrder(t *testing.T) {
	e := apitest.New(t)
	tok := create(t, e, e.MemberA, v1, obj{})
	tx, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context()) //nolint:errcheck // commit 之後沒有作用
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM users WHERE id = ANY ($1) ORDER BY id FOR UPDATE", []int64{e.MemberA.ID, e.Super.ID}); err != nil {
		t.Fatal(err)
	}
	done := e.Async(&e.Super, http.MethodPatch, tok["url"].(string), obj{"description": "x"})
	e.WaitForLockWaiters(1)
	if _, err := auth.NewTokens(e.Pool, e.Settings).WithTx(tx).DeleteUser(t.Context(), nil, e.MemberA.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	want(t, e.Await(done), http.StatusNotFound)
}

// sessionCookie 以 gateway 的 login/ 登入，回傳 Cookie header。
func sessionCookie(t *testing.T, e *env, u identity.User) string {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, v1+"login/",
		strings.NewReader(url.Values{"username": {u.Username}, "password": {apitest.Password}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.H.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.CookieName {
			return "Cookie: " + c.Name + "=" + c.Value
		}
	}
	t.Fatalf("login: %d %s", rec.Code, rec.Body)
	return ""
}

// whileLocked 在另一個交易中鎖住使用者，送出請求並等它等待這個鎖，再執行 revoke 後 commit：模擬請求
// 通過驗證之後、寫入之前，憑證被撤銷（例如卡在請求內容中間的請求）。
func whileLocked(t *testing.T, e *env, userID int64, send func() <-chan *httptest.ResponseRecorder, revoke string) *httptest.ResponseRecorder {
	t.Helper()
	tx, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // commit 之後沒有作用
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", userID); err != nil {
		t.Fatal(err)
	}
	done := send()
	e.WaitForLockWaiters(1)
	if revoke != "" {
		if _, err := tx.Exec(t.Context(), revoke, userID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	return e.Await(done)
}

// 憑證在驗證之後被撤銷時，不能再建立 token 或修改使用者（ADR 0032）。
func TestRevokedWhileWaiting(t *testing.T) {
	const (
		reset         = "UPDATE users SET password_version = password_version + 1 WHERE id = $1"
		revokeTokens  = "DELETE FROM tokens WHERE user_id = $1"
		logout        = "DELETE FROM sessions WHERE user_id = $1"
		deleteUser    = "DELETE FROM users WHERE id = $1"
		notRevoked    = ""
		invalidToken  = "Invalid token."
		invalidBasic  = "Invalid username/password."
		notAuthorized = "Authentication credentials were not provided."
	)
	for _, c := range []struct {
		name, method, revoke string
		code                 int
		detail               string
		left                 int // 之後的 token 數
	}{
		{"token revoked", "token", revokeTokens, 401, invalidToken, 0},
		{"token, user deleted", "token", deleteUser, 401, invalidToken, 0},
		{"token changed to read", "token", "UPDATE tokens SET scope = 'read' WHERE user_id = $1", 401, invalidToken, 1},
		{"token expired", "token", "UPDATE tokens SET expires = now() WHERE user_id = $1", 401, invalidToken, 1},
		{"token", "token", notRevoked, 201, "", 2},
		{"password reset", "basic", reset, 401, invalidBasic, 0},
		{"basic", "basic", notRevoked, 201, "", 1},
		{"session revoked", "session", logout, 401, notAuthorized, 0},
		{"session expired", "session", "UPDATE sessions SET expires = now() WHERE user_id = $1", 401, notAuthorized, 0},
		{"session", "session", notRevoked, 201, "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := apitest.New(t)
			var u *identity.User
			var headers []string
			switch c.method {
			case "token":
				headers = []string{bearer(create(t, e, e.MemberA, v1, obj{}))}
			case "basic":
				u = &e.MemberA
			case "session":
				headers = []string{sessionCookie(t, e, e.MemberA)}
			}
			rec := whileLocked(t, e, e.MemberA.ID, func() <-chan *httptest.ResponseRecorder {
				return e.Async(u, http.MethodPost, v1+"tokens/", obj{}, headers...)
			}, c.revoke)
			m := want(t, rec, c.code)
			if c.detail != "" && m["detail"] != c.detail {
				t.Errorf("detail = %v, want %q", m["detail"], c.detail)
			}
			var n int
			if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM tokens").Scan(&n); err != nil || n != c.left {
				t.Errorf("tokens = %d, want %d, %v", n, c.left, err)
			}
		})
	}

	// 修改自己的密碼也一樣：管理者重設之後，卡住的請求不能把密碼改回去。
	e := apitest.New(t)
	rec := whileLocked(t, e, e.MemberA.ID, func() <-chan *httptest.ResponseRecorder {
		return e.Async(&e.MemberA, http.MethodPatch, v1+"users/"+id(e.MemberA.ID)+"/", obj{"password": "Attacker-pw-1"})
	}, reset)
	want(t, rec, http.StatusUnauthorized)
	if _, err := e.IDs.Authenticate(t.Context(), "memberA", "Attacker-pw-1"); err == nil {
		t.Error("the password was changed after the reset")
	}
}

// 清理過期的 token 時略過其他交易鎖住的，不等待。
func TestCleanupSkipsLocked(t *testing.T) {
	e := apitest.New(t)
	a, b := create(t, e, e.MemberA, v1, obj{}), create(t, e, e.MemberA, v1, obj{})
	exec(t, e, "UPDATE tokens SET expires = now()")
	tx, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // 只用來鎖住
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM tokens WHERE id = $1 FOR UPDATE", a["id"]); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if n, err := auth.NewTokens(e.Pool, e.Settings).DeleteExpired(ctx); n != 1 || err != nil {
		t.Errorf("DeleteExpired = %d, %v", n, err)
	}
	var left []int64
	if err := tx.QueryRow(t.Context(), "SELECT array_agg(id) FROM tokens").Scan(&left); err != nil || len(left) != 1 || float64(left[0]) != a["id"] {
		t.Errorf("tokens left = %v (deleted %v), %v", left, b["id"], err)
	}
}

// controller API 的詳細頁與 personal_tokens/ 的 application 是唯讀，同 AWX。
func TestApplicationReadOnly(t *testing.T) {
	e := apitest.New(t)
	tok := create(t, e, e.MemberA, v2, obj{})
	sub := v2 + "users/" + id(e.MemberA.ID) + "/"
	for _, c := range []struct {
		path, method string
		listed       bool
	}{
		{v2 + "tokens/", "POST", true}, {sub + "tokens/", "POST", true},
		{tok["url"].(string), "PUT", false}, {sub + "personal_tokens/", "POST", false},
		{v1 + "tokens/", "POST", true}, {v1 + "tokens/" + id(int64(tok["id"].(float64))) + "/", "PUT", true},
	} {
		m := want(t, e.Do(&e.MemberA, http.MethodOptions, c.path, nil), http.StatusOK)
		fields, _ := m["actions"].(obj)[c.method].(obj)
		if fields == nil || (fields["application"] != nil) != c.listed {
			t.Errorf("OPTIONS %s %s: application listed = %t, want %t", c.path, c.method, !c.listed, c.listed)
		}
	}
}
