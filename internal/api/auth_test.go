package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

// authEnv 是以實際資料庫組成的 API handler，另外掛上需要驗證的測試 endpoint：
// /api/v2/secret/（GET、POST）與 /api/gateway/v1/secret/（GET）。
type authEnv struct {
	h        http.Handler
	pool     *pgxpool.Pool
	users    *identity.Service
	settings *settings.Store
	sessions *auth.Sessions
	alice    identity.User
	log      *syncBuffer
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()
	ctx := t.Context()
	pool := migrated.NewPool(t)
	e := &authEnv{log: &syncBuffer{}, pool: pool}
	logger := slog.New(slog.NewTextHandler(e.log, nil))
	e.settings = settings.NewStore(settings.NewDefaultRegistry(), pool, nil, logger)
	fast := password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	e.users = identity.New(pool, password.New(fast, 0), logger)
	e.sessions = auth.NewSessions(pool, true)
	var err error
	e.alice, err = e.users.CreateUser(ctx, nil, identity.User{Username: "alice"}, "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	whoami := func(w http.ResponseWriter, r *http.Request) {
		id := auth.FromContext(r.Context()).Identity
		render.JSON(w, http.StatusOK, map[string]string{"username": id.User.Username, "method": string(id.Method)})
	}
	e.h = newHandler(Options{Version: "1", Node: "n", Settings: e.settings, Users: e.users, Sessions: e.sessions, Tokens: auth.NewTokens(pool, e.settings), Limiter: auth.NewLimiter(pool, logger), Logger: logger},
		func(mux *http.ServeMux) {
			endpoint.Register(mux, "/api/v2/secret/{$}", endpoint.Endpoint{
				Name: "Secret", Handlers: map[string]http.HandlerFunc{http.MethodGet: whoami, http.MethodPost: whoami},
			})
			endpoint.Register(mux, "/api/gateway/v1/secret/{$}", endpoint.Endpoint{
				Name: "Secret", Handlers: map[string]http.HandlerFunc{http.MethodGet: whoami},
			})
		})
	return e
}

// request 是一個測試請求；header 以 "Name: value" 給定。
func (e *authEnv) request(t *testing.T, method, path, contentType, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	for _, h := range headers {
		k, v, _ := strings.Cut(h, ": ")
		if k == "RemoteAddr" { // 不是 header：設定連線的來源位址
			r.RemoteAddr = v
			continue
		}
		r.Header.Add(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return rec
}

func basic(username, pw string) string {
	return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+pw))
}

// login 以表單登入，回傳 session cookie 的 header。
func (e *authEnv) login(t *testing.T) string {
	t.Helper()
	rec := e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded",
		url.Values{"username": {"alice"}, "password": {"s3cret"}, "next": {"/api/v2/"}}.Encode())
	if rec.Code != http.StatusFound {
		t.Fatalf("login status = %d, body = %s", rec.Code, rec.Body)
	}
	c := sessionCookie(t, rec)
	return "Cookie: " + c.Name + "=" + c.Value
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.CookieName {
			return c
		}
	}
	t.Fatalf("no %s cookie in %v", auth.CookieName, rec.Header().Values("Set-Cookie"))
	return nil
}

func detail(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var d render.Detail
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("body %s: %v", rec.Body, err)
	}
	return d.Detail
}

const (
	notProvided = "Authentication credentials were not provided. To establish a login session, visit /api/login/."
	invalid     = "Invalid username/password. To establish a login session, visit /api/login/."
)

func TestNotAuthenticated(t *testing.T) {
	e := newAuthEnv(t)
	tests := []struct {
		name, method, path, challenge, detail string
	}{
		{"controller", http.MethodGet, "/api/v2/secret/", "Bearer realm=api", notProvided},
		{"options", http.MethodOptions, "/api/v2/secret/", "Bearer realm=api", notProvided},
		// 驗證先於方法的檢查：沒有憑證時不支援的方法也是 401。
		{"method not allowed", http.MethodDelete, "/api/v2/secret/", "Bearer realm=api", notProvided},
		{"gateway", http.MethodGet, "/api/gateway/v1/secret/", "Session", "Authentication credentials were not provided."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.request(t, tt.method, tt.path, "", "")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != tt.challenge {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tt.challenge)
			}
			if rec.Header().Get("Allow") == "" {
				t.Error("401 has no Allow header")
			}
			if got := detail(t, rec); got != tt.detail {
				t.Errorf("detail = %q, want %q", got, tt.detail)
			}
		})
	}

	// 匿名的 endpoint 不需要憑證。
	if rec := e.request(t, http.MethodGet, "/api/v2/ping/", "", ""); rec.Code != http.StatusOK {
		t.Errorf("ping status = %d", rec.Code)
	}
	// /api/ 下不存在的路徑仍是 404，不是 401。
	if rec := e.request(t, http.MethodGet, "/api/v2/nothing/", "", ""); rec.Code != http.StatusNotFound {
		t.Errorf("unknown path status = %d", rec.Code)
	}
}

func TestBasic(t *testing.T) {
	e := newAuthEnv(t)
	rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic("alice", "s3cret"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"method":"basic"`) {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	// Basic 不建立 session，也不回 Session-Timeout。
	if len(rec.Result().Cookies()) != 0 || rec.Header().Get("Session-Timeout") != "" {
		t.Errorf("Basic response sets cookies %v / Session-Timeout %q", rec.Result().Cookies(), rec.Header().Get("Session-Timeout"))
	}
	// Basic 不檢查 CSRF。
	rec = e.request(t, http.MethodPost, "/api/v2/secret/", "", "", basic("alice", "s3cret"), "Sec-Fetch-Site: cross-site")
	if rec.Code != http.StatusOK {
		t.Errorf("cross-site POST with Basic: status = %d, body = %s", rec.Code, rec.Body)
	}

	tests := []struct {
		name, header, detail string
	}{
		{"wrong password", basic("alice", "wrong"), invalid},
		{"unknown user", basic("bob", "s3cret"), invalid},
		{"no credentials", "Authorization: Basic", "Invalid basic header. No credentials provided. To establish a login session, visit /api/login/."},
		{"spaces", "Authorization: Basic a b", "Invalid basic header. Credentials string should not contain spaces. To establish a login session, visit /api/login/."},
		{"not base64", "Authorization: Basic !!!", "Invalid basic header. Credentials not correctly base64 encoded. To establish a login session, visit /api/login/."},
		{"no colon", "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("alice")), "Invalid basic header. Credentials not correctly base64 encoded. To establish a login session, visit /api/login/."},
		// PostgreSQL 的 text 不接受的帳號是帳密錯誤，不是 500。
		{"NUL in username", basic("ali\x00ce", "s3cret"), invalid},
		{"invalid UTF-8 username", basic("\xff", "s3cret"), invalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 憑證錯誤時，匿名的 endpoint 也回 401（與 DRF 相同）。
			for _, path := range []string{"/api/v2/secret/", "/api/v2/ping/"} {
				rec := e.request(t, http.MethodGet, path, "", "", tt.header)
				if rec.Code != http.StatusUnauthorized || detail(t, rec) != tt.detail {
					t.Errorf("%s: status = %d, body = %s", path, rec.Code, rec.Body)
				}
			}
		})
	}
	if log := e.log.String(); !strings.Contains(log, "username=bob") || strings.Contains(log, "s3cret") || strings.Contains(log, "wrong") {
		t.Errorf("log should record the username but not the password:\n%s", log)
	}

	// 不認得的 scheme 視為沒有憑證。
	if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", "Authorization: Digest x"); detail(t, rec) != notProvided {
		t.Errorf("Digest: %d %s", rec.Code, rec.Body)
	}

	// AUTH_BASIC_ENABLED 為 false 時，Basic 視為沒有憑證。
	if err := e.settings.Set(t.Context(), map[string]json.RawMessage{"AUTH_BASIC_ENABLED": json.RawMessage("false")}); err != nil {
		t.Fatal(err)
	}
	if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic("alice", "s3cret")); detail(t, rec) != notProvided {
		t.Errorf("Basic disabled: %d %s", rec.Code, rec.Body)
	}
}

func TestLogin(t *testing.T) {
	e := newAuthEnv(t)
	ctx := t.Context()
	rec := e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded",
		url.Values{"username": {"alice"}, "password": {"s3cret"}, "next": {"/api/v2/ping/"}}.Encode())
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/api/v2/ping/" {
		t.Fatalf("status = %d, Location = %q, body = %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	if got := rec.Header().Get("X-API-Session-Cookie-Name"); got != auth.CookieName {
		t.Errorf("X-API-Session-Cookie-Name = %q", got)
	}
	c := sessionCookie(t, rec)
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != 1800 {
		t.Errorf("cookie attributes = %+v", c)
	}
	u, err := e.users.GetUser(ctx, e.alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if u.LastLogin == nil {
		t.Error("last_login was not updated")
	}

	cookie := "Cookie: " + c.Name + "=" + c.Value
	rec = e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"method":"session"`) {
		t.Fatalf("session request: %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Session-Timeout"); got != "1800" {
		t.Errorf("Session-Timeout = %q", got)
	}

	// JSON 也可以登入；/api/controller/login/ 也可以使用。再次登入時換新的 session，舊的失效。
	// JSON 沒有 next 時與表單相同，改用 query string 的 next。
	body, _ := json.Marshal(map[string]string{"username": "alice", "password": "s3cret"})
	rec = e.request(t, http.MethodPost, "/api/controller/login/?next=/api/controller/", "application/json", string(body), cookie)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/api/controller/" {
		t.Fatalf("JSON login: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	if sessionCookie(t, rec).Value == c.Value {
		t.Error("login reused the previous session token")
	}
	if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie); rec.Code != http.StatusUnauthorized {
		t.Errorf("previous session still valid: %d", rec.Code)
	}
}

func TestLoginFailure(t *testing.T) {
	e := newAuthEnv(t)
	form := "application/x-www-form-urlencoded"
	rec := e.request(t, http.MethodPost, "/api/login/", form, url.Values{"username": {"alice"}, "password": {"wrong"}}.Encode())
	if rec.Code != http.StatusUnauthorized || detail(t, rec) != "Invalid username/password." {
		t.Errorf("wrong password: %d %s", rec.Code, rec.Body)
	}
	// 401 帶 WWW-Authenticate，與 controller API 相同。
	if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer realm=api" {
		t.Errorf("WWW-Authenticate = %q", got)
	}
	// PostgreSQL 的 text 不接受的帳號（表單與 JSON）也是 401，不是 500。
	for _, body := range []struct{ contentType, body string }{
		{form, "username=ali%00ce&password=s3cret"},
		{form, "username=%FF&password=s3cret"},
		{"application/json", `{"username": "ali\u0000ce", "password": "s3cret"}`},
	} {
		if rec := e.request(t, http.MethodPost, "/api/login/", body.contentType, body.body); rec.Code != http.StatusUnauthorized {
			t.Errorf("login %s: %d %s", body.body, rec.Code, rec.Body)
		}
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("failed login sets cookies %v", rec.Result().Cookies())
	}
	if log := e.log.String(); !strings.Contains(log, "authentication failed") || !strings.Contains(log, "username=alice") || strings.Contains(log, "wrong") {
		t.Errorf("log should record the failure without the password:\n%s", log)
	}
	// 跨站的登入請求（login CSRF）被拒絕。
	rec = e.request(t, http.MethodPost, "/api/login/", form,
		url.Values{"username": {"alice"}, "password": {"s3cret"}}.Encode(), "Sec-Fetch-Site: cross-site")
	if rec.Code != http.StatusForbidden || !strings.HasPrefix(detail(t, rec), "CSRF Failed: ") {
		t.Errorf("cross-site login: %d %s", rec.Code, rec.Body)
	}
	if rec := e.request(t, http.MethodGet, "/api/login/", "", ""); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Errorf("GET login: %d Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	if rec := e.request(t, http.MethodPost, "/api/login/", "application/json", "{"); rec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: %d", rec.Code)
	}
}

func TestSafeNext(t *testing.T) {
	for next, want := range map[string]string{
		"":                       "/api/",
		"/api/v2/":               "/api/v2/",
		"/api/v2/?a=b":           "/api/v2/?a=b",
		"//evil.example/":        "/api/",
		"/\\evil.example/":       "/api/",
		"https://evil.example/":  "/api/",
		"api/v2/":                "/api/",
		"/api/\r\nSet-Cookie: x": "/api/",
	} {
		if got := safeNext(next); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", next, got, want)
		}
	}
}

func TestSessionCSRF(t *testing.T) {
	e := newAuthEnv(t)
	cookie := e.login(t)
	tests := []struct {
		name    string
		method  string
		headers []string
		want    int
	}{
		{"same-origin POST", http.MethodPost, []string{"Sec-Fetch-Site: same-origin"}, http.StatusOK},
		{"non-browser POST", http.MethodPost, nil, http.StatusOK},
		{"cross-site POST", http.MethodPost, []string{"Sec-Fetch-Site: cross-site"}, http.StatusForbidden},
		{"origin mismatch POST", http.MethodPost, []string{"Origin: https://evil.example"}, http.StatusForbidden},
		{"cross-site GET", http.MethodGet, []string{"Sec-Fetch-Site: cross-site"}, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.request(t, tt.method, "/api/v2/secret/", "", "", append([]string{cookie}, tt.headers...)...)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tt.want, rec.Body)
			}
			if tt.want == http.StatusForbidden && detail(t, rec) != "CSRF Failed: Cross-origin request rejected." {
				t.Errorf("detail = %q", detail(t, rec))
			}
		})
	}
}

// Authorization header 優先於 session cookie（ADR 0024）：帶 Basic 的請求不受 cookie jar 中的 session 影響。
func TestHeaderBeforeSession(t *testing.T) {
	e := newAuthEnv(t)
	cookie := e.login(t)
	rec := e.request(t, http.MethodPost, "/api/v2/secret/", "", "", cookie, basic("alice", "s3cret"), "Sec-Fetch-Site: cross-site")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"method":"basic"`) {
		t.Errorf("status = %d, body = %s", rec.Code, rec.Body)
	}
	// header 的憑證錯誤時不改用 session。
	rec = e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie, basic("alice", "wrong"))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong Basic with valid session: status = %d", rec.Code)
	}
}

// token 排在 session 之前：有 token 時不看 session，錯誤的 token 也不會退回 session。
func TestTokenBeforeSession(t *testing.T) {
	e := newAuthEnv(t)
	cookie := e.login(t)
	_, value, err := auth.NewTokens(e.pool, e.settings).Create(t.Context(), &auth.Identity{User: e.alice}, auth.ScopeWrite, "")
	if err != nil {
		t.Fatal(err)
	}
	before, err := e.users.GetUser(t.Context(), e.alice.ID)
	if err != nil || before.LastLogin == nil {
		t.Fatalf("last_login = %v, %v", before.LastLogin, err)
	}
	// token 不檢查 CSRF，不建立也不延長 session，不更新 last_login。
	e.expireSoon(t)
	rec := e.request(t, http.MethodPost, "/api/v2/secret/", "", "", cookie, "Authorization: Bearer "+value, "Sec-Fetch-Site: cross-site")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"method":"token"`) || len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("token with a session: %d %s, Set-Cookie %v", rec.Code, rec.Body, rec.Header().Values("Set-Cookie"))
	}
	rec = e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie, "Authorization: Bearer "+value+"x")
	if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(detail(t, rec), "Invalid token.") {
		t.Errorf("invalid token with a session: %d %s", rec.Code, rec.Body)
	}
	after, err := e.users.GetUser(t.Context(), e.alice.ID)
	if err != nil || !after.LastLogin.Equal(*before.LastLogin) {
		t.Errorf("last_login = %v, want %v, %v", after.LastLogin, before.LastLogin, err)
	}
	if log := e.log.String(); strings.Contains(log, value) || !strings.Contains(log, "method=token") {
		t.Error("log should record the failed token authentication but not the token")
	}
}

func TestLogout(t *testing.T) {
	e := newAuthEnv(t)
	for _, tt := range []struct {
		method, path string
	}{
		{http.MethodGet, "/api/logout/?next=/api/v2/ping/"},
		{http.MethodPost, "/api/controller/logout/?next=/api/v2/ping/"},
	} {
		t.Run(tt.method, func(t *testing.T) {
			cookie := e.login(t)
			rec := e.request(t, tt.method, tt.path, "", "", cookie)
			if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/api/v2/ping/" {
				t.Fatalf("status = %d, Location = %q", rec.Code, rec.Header().Get("Location"))
			}
			if c := sessionCookie(t, rec); c.MaxAge >= 0 || c.Value != "" {
				t.Errorf("cookie not cleared: %+v", c)
			}
			if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie); rec.Code != http.StatusUnauthorized {
				t.Errorf("session still valid after logout: %d", rec.Code)
			}
		})
	}
	// 跨站的登出（POST，以及瀏覽器標示為跨站的 GET）被拒絕，session 仍有效。
	cookie := e.login(t)
	for _, tt := range []struct{ method, site string }{
		{http.MethodPost, "cross-site"},
		{http.MethodGet, "cross-site"},
		{http.MethodGet, "same-site"},
	} {
		if rec := e.request(t, tt.method, "/api/logout/", "", "", cookie, "Sec-Fetch-Site: "+tt.site); rec.Code != http.StatusForbidden {
			t.Errorf("%s logout from %s: %d", tt.method, tt.site, rec.Code)
		}
	}
	if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie); rec.Code != http.StatusOK {
		t.Errorf("session invalid after rejected logout: %d", rec.Code)
	}
	// HEAD 是安全方法，不接受登出。
	if rec := e.request(t, http.MethodHead, "/api/logout/", "", "", cookie); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, POST" {
		t.Errorf("HEAD logout: %d Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	// 直接輸入網址（Sec-Fetch-Site: none）可以登出。
	if rec := e.request(t, http.MethodGet, "/api/logout/", "", "", cookie, "Sec-Fetch-Site: none"); rec.Code != http.StatusFound {
		t.Errorf("direct navigation logout: %d", rec.Code)
	}
}

// expireSoon 把所有 session 的到期時間改為 10 分鐘後（少於逾時減 1 分鐘，下次使用時要延長）。
func (e *authEnv) expireSoon(t *testing.T) {
	t.Helper()
	if _, err := e.pool.Exec(t.Context(), `UPDATE sessions SET expires = now() + interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
}

func (e *authEnv) expires(t *testing.T) string {
	t.Helper()
	var s string
	if err := e.pool.QueryRow(t.Context(), `SELECT expires::text FROM sessions`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// 延長 session 時重送 cookie；不需要延長時不送。被 CSRF 拒絕的請求不延長。
func TestSessionRefresh(t *testing.T) {
	e := newAuthEnv(t)
	cookie := e.login(t)
	if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie); rec.Code != http.StatusOK || len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("fresh session: %d Set-Cookie %v", rec.Code, rec.Header().Values("Set-Cookie"))
	}

	e.expireSoon(t)
	before := e.expires(t)
	rec := e.request(t, http.MethodPost, "/api/v2/secret/", "", "", cookie, "Sec-Fetch-Site: cross-site")
	if rec.Code != http.StatusForbidden || len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("cross-site POST: %d Set-Cookie %v", rec.Code, rec.Header().Values("Set-Cookie"))
	}
	if after := e.expires(t); after != before {
		t.Errorf("rejected request extended the session: %s -> %s", before, after)
	}

	rec = e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if c := sessionCookie(t, rec); c.MaxAge != 1800 || "Cookie: "+c.Name+"="+c.Value != cookie {
		t.Errorf("refreshed cookie = %+v", c)
	}
	if e.expires(t) == before {
		t.Error("session was not extended")
	}
}

// 登出與再次登入時，withAuth 為舊 session 重送的 cookie 不留在回應中。
func TestSingleSetCookie(t *testing.T) {
	e := newAuthEnv(t)
	cookie := e.login(t)
	e.expireSoon(t)
	rec := e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded",
		url.Values{"username": {"alice"}, "password": {"s3cret"}}.Encode(), cookie)
	if got := rec.Header().Values("Set-Cookie"); rec.Code != http.StatusFound || len(got) != 1 {
		t.Fatalf("login: %d Set-Cookie %v", rec.Code, got)
	}
	cookie = "Cookie: " + auth.CookieName + "=" + sessionCookie(t, rec).Value
	e.expireSoon(t)
	rec = e.request(t, http.MethodPost, "/api/logout/", "", "", cookie)
	if got := rec.Header().Values("Set-Cookie"); rec.Code != http.StatusFound || len(got) != 1 || sessionCookie(t, rec).MaxAge >= 0 {
		t.Errorf("logout: %d Set-Cookie %v", rec.Code, got)
	}
}

// 刪除使用者時 session 一併失效。
func TestSessionOfDeletedUser(t *testing.T) {
	e := newAuthEnv(t)
	cookie := e.login(t)
	if err := e.users.DeleteUser(t.Context(), nil, e.alice.ID); err != nil {
		t.Fatal(err)
	}
	if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie); rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d", rec.Code)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

var _ io.Writer = (*syncBuffer)(nil)

// set 修改執行期設定，v 是 JSON。
func (e *authEnv) set(t *testing.T, key, v string) {
	t.Helper()
	if err := e.settings.Set(t.Context(), map[string]json.RawMessage{key: json.RawMessage(v)}); err != nil {
		t.Fatal(err)
	}
}

// CSRF_TRUSTED_ORIGINS 中的來源通過 session 寫入請求、登入與登出的 CSRF 檢查（ADR 0040）。
func TestCSRFTrustedOrigins(t *testing.T) {
	e := newAuthEnv(t)
	cookie := e.login(t)
	proxy := "Origin: https://proxy.example"
	loginForm := url.Values{"username": {"alice"}, "password": {"s3cret"}}.Encode()
	check := func(name string, want int) {
		t.Helper()
		if rec := e.request(t, http.MethodPost, "/api/v2/secret/", "", "", cookie, proxy); rec.Code != want {
			t.Errorf("%s: POST = %d, want %d; body = %s", name, rec.Code, want, rec.Body)
		}
		wantLogin := http.StatusFound
		if want == http.StatusForbidden {
			wantLogin = http.StatusForbidden
		}
		if rec := e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded", loginForm, proxy); rec.Code != wantLogin {
			t.Errorf("%s: login = %d, want %d", name, rec.Code, wantLogin)
		}
	}
	sameSite := func(want int) {
		t.Helper()
		// 瀏覽器的 same-site 請求（例如 UI 在另一個子網域）：主要的使用情境。
		if rec := e.request(t, http.MethodPost, "/api/v2/secret/", "", "", cookie, proxy, "Sec-Fetch-Site: same-site"); rec.Code != want {
			t.Errorf("same-site POST = %d, want %d", rec.Code, want)
		}
	}
	check("untrusted", http.StatusForbidden)
	sameSite(http.StatusForbidden)
	e.set(t, "CSRF_TRUSTED_ORIGINS", `["https://other.example", "https://proxy.example"]`)
	check("trusted", http.StatusOK)
	sameSite(http.StatusOK)
	// 其他來源仍然拒絕。
	if rec := e.request(t, http.MethodPost, "/api/v2/secret/", "", "", cookie, "Origin: https://evil.example"); rec.Code != http.StatusForbidden {
		t.Errorf("evil origin: status = %d", rec.Code)
	}
	// 登出的 POST 也信任。
	if rec := e.request(t, http.MethodPost, "/api/logout/", "", "", cookie, proxy); rec.Code != http.StatusFound {
		t.Errorf("logout: status = %d, body = %s", rec.Code, rec.Body)
	}
	// 寫入時拒絕沒有 scheme、有路徑或萬用字元的值（訊息同 AWX 的部分）。
	for v, msg := range map[string]string{
		`["proxy.example"]`:              "must start with a scheme",
		`["https://proxy.example/path"]`: "is not a valid origin",
		`["https://*.example.com"]`:      "is not a valid origin",
		`["https://Proxy.example"]`:      "is not a valid origin",
		`["https://proxy.example:443"]`:  "is not a valid origin",
		`["https://"]`:                   "is not a valid origin",
	} {
		err := e.settings.Set(t.Context(), map[string]json.RawMessage{"CSRF_TRUSTED_ORIGINS": json.RawMessage(v)})
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("Set(%s) = %v, want %q", v, err, msg)
		}
	}
}

// SESSIONS_PER_USER：登入之後刪除超過上限的舊 session（同 AWX，ADR 0040）。
func TestSessionsPerUser(t *testing.T) {
	e := newAuthEnv(t)
	valid := func(cookie string) bool {
		t.Helper()
		return e.request(t, http.MethodGet, "/api/v2/secret/", "", "", cookie).Code == http.StatusOK
	}
	// 預設 -1：不限制。
	c1, c2 := e.login(t), e.login(t)
	if !valid(c1) || !valid(c2) {
		t.Fatal("sessions were removed without a limit")
	}
	e.set(t, "SESSIONS_PER_USER", "2")
	c3 := e.login(t)
	if valid(c1) || !valid(c2) || !valid(c3) {
		t.Errorf("limit 2: c1=%t c2=%t c3=%t, want false true true", valid(c1), valid(c2), valid(c3))
	}
	// 其他使用者的 session 不受影響。
	if _, err := e.users.CreateUser(t.Context(), nil, identity.User{Username: "bob"}, "s3cret"); err != nil {
		t.Fatal(err)
	}
	rec := e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded", url.Values{"username": {"bob"}, "password": {"s3cret"}}.Encode())
	bob := sessionCookie(t, rec)
	e.set(t, "SESSIONS_PER_USER", "1")
	c4 := e.login(t)
	if valid(c2) || valid(c3) || !valid(c4) || !valid("Cookie: "+bob.Name+"="+bob.Value) {
		t.Errorf("limit 1: c2=%t c3=%t c4=%t, want only c4 and bob's", valid(c2), valid(c3), valid(c4))
	}
	// 帶自己的舊 cookie 登入：舊的 session 先刪除，不計入上限。
	rec = e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded", url.Values{"username": {"alice"}, "password": {"s3cret"}}.Encode(), c4)
	c5 := "Cookie: " + sessionCookie(t, rec).Name + "=" + sessionCookie(t, rec).Value
	if valid(c4) || !valid(c5) {
		t.Errorf("relogin: c4=%t c5=%t, want false true", valid(c4), valid(c5))
	}
	// 0：同 AWX，新的 session 也被刪除，登入回應成功但 cookie 無效。
	e.set(t, "SESSIONS_PER_USER", "0")
	if c6 := e.login(t); valid(c6) || valid(c5) {
		t.Errorf("limit 0: c5=%t c6=%t, want both invalid", valid(c5), valid(c6))
	}
	if err := e.settings.Set(t.Context(), map[string]json.RawMessage{"SESSIONS_PER_USER": json.RawMessage("-2")}); err == nil {
		t.Error("SESSIONS_PER_USER = -2 accepted")
	}
}

// 同時登入時仍然遵守上限，每個登入的 session 在它 commit 時都是最新的（ADR 0040）。
func TestSessionsPerUserConcurrent(t *testing.T) {
	e := newAuthEnv(t)
	e.set(t, "SESSIONS_PER_USER", "1")
	const n = 8
	cookies := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			rec := e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded", url.Values{"username": {"alice"}, "password": {"s3cret"}}.Encode())
			if rec.Code != http.StatusFound {
				t.Errorf("login %d: status = %d", i, rec.Code)
				return
			}
			for _, c := range rec.Result().Cookies() {
				if c.Name == auth.CookieName {
					cookies[i] = "Cookie: " + c.Name + "=" + c.Value
				}
			}
		})
	}
	wg.Wait()
	var count int
	for _, c := range cookies {
		if c != "" && e.request(t, http.MethodGet, "/api/v2/secret/", "", "", c).Code == http.StatusOK {
			count++
		}
	}
	if count != 1 {
		t.Errorf("valid sessions after %d concurrent logins = %d, want 1", n, count)
	}
	var stored int
	if err := e.pool.QueryRow(t.Context(), "SELECT count(*) FROM sessions WHERE user_id = $1", e.alice.ID).Scan(&stored); err != nil || stored != 1 {
		t.Errorf("stored sessions = %d, %v; want 1", stored, err)
	}
}

// 驗證失敗的次數限制（ADR 0041）：同一個帳號與來源位址失敗 5 次後鎖定，Basic 與 session 登入共用計數。
func TestAuthFailureLimit(t *testing.T) {
	e := newAuthEnv(t)
	secret := func(pw string, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		return e.request(t, http.MethodGet, "/api/v2/secret/", "", "", append([]string{basic("alice", pw)}, headers...)...)
	}
	login := func(pw string) *httptest.ResponseRecorder {
		t.Helper()
		return e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded", url.Values{"username": {"alice"}, "password": {pw}}.Encode())
	}
	for i := range 4 {
		if rec := secret("wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: status = %d", i+1, rec.Code)
		}
	}
	// 失敗之間成功一次會清除計數。
	if rec := secret("s3cret"); rec.Code != http.StatusOK {
		t.Fatalf("success: status = %d", rec.Code)
	}
	for range 4 {
		secret("wrong")
	}
	if rec := login("wrong"); rec.Code != http.StatusUnauthorized { // 第 5 次（session 登入）
		t.Fatalf("5th failure: status = %d", rec.Code)
	}
	for _, rec := range []*httptest.ResponseRecorder{secret("s3cret"), login("s3cret")} {
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" ||
			!strings.HasPrefix(detail(t, rec), "Request was throttled. Expected available in ") {
			t.Errorf("locked: status = %d, Retry-After = %q, body = %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
		}
	}
	// 其他來源位址不受影響。
	if rec := secret("s3cret", "RemoteAddr: 198.51.100.7:1"); rec.Code != http.StatusOK {
		t.Errorf("other address: status = %d", rec.Code)
	}
	// 鎖定結束後再失敗，鎖定的時間加倍。
	if _, err := e.pool.Exec(t.Context(), "UPDATE auth_failures SET locked_until = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if rec := secret("wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after lock: status = %d", rec.Code)
	}
	if rec := secret("s3cret"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "120" {
		t.Errorf("second lock: status = %d, Retry-After = %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	// 最後一次失敗與鎖定都超過 15 分鐘後重新計算；成功時刪除計數。
	if _, err := e.pool.Exec(t.Context(), "UPDATE auth_failures SET locked_until = now() - interval '16 minutes', last_failure = now() - interval '20 minutes'"); err != nil {
		t.Fatal(err)
	}
	secret("wrong")
	var failures int
	if err := e.pool.QueryRow(t.Context(), "SELECT failures FROM auth_failures").Scan(&failures); err != nil || failures != 1 {
		t.Errorf("failures after the window = %d, %v; want 1", failures, err)
	}
	if rec := secret("s3cret"); rec.Code != http.StatusOK {
		t.Errorf("success: status = %d", rec.Code)
	}
	var rows int
	if err := e.pool.QueryRow(t.Context(), "SELECT count(*) FROM auth_failures").Scan(&rows); err != nil || rows != 0 {
		t.Errorf("rows after success = %d, %v", rows, err)
	}
	// 不存在的帳號同樣計數，不能以 429 與 401 的差別判斷帳號是否存在。
	for range 5 {
		e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic("nobody", "wrong"))
	}
	if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic("nobody", "x")); rec.Code != http.StatusTooManyRequests {
		t.Errorf("unknown user: status = %d", rec.Code)
	}
}

// 驗證失敗的 log 在副本中節流：同一個（方式, 帳號, 來源位址）在 1 分鐘內只記一筆，Basic、token 與 session
// 登入各自計算（ADR 0041、#33）。
func TestAuthFailureLogThrottled(t *testing.T) {
	e := newAuthEnv(t)
	for range 3 {
		e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic("alice", "wrong"))
		e.request(t, http.MethodGet, "/api/v2/secret/", "", "", "Authorization: Bearer playcue_pat_invalid")
	}
	e.request(t, http.MethodPost, "/api/login/", "application/x-www-form-urlencoded", "username=alice&password=wrong")
	e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic("bob", "wrong"))
	got := map[string]int{}
	for line := range strings.Lines(e.log.String()) {
		if !strings.Contains(line, "authentication failed") {
			continue
		}
		for _, m := range []string{"method=basic username=alice", "method=token", "method=session username=alice", "method=basic username=bob"} {
			if strings.Contains(line, m) {
				got[m]++
			}
		}
	}
	for _, m := range []string{"method=basic username=alice", "method=token", "method=session username=alice", "method=basic username=bob"} {
		if got[m] != 1 {
			t.Errorf("%q logged %d times, want 1\n%s", m, got[m], e.log.String())
		}
	}
}

// 同時送出的嘗試在一個副本中最多驗證到達到門檻為止，之後的都看到鎖定；正確密碼的並行請求只是依序驗證，
// 不會被鎖定（ADR 0041）。
func TestAuthFailureLimitConcurrent(t *testing.T) {
	concurrent := func(t *testing.T, e *authEnv, n int, user, pw string) map[int]int {
		t.Helper()
		codes := make([]int, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				codes[i] = e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic(user, pw)).Code
			})
		}
		wg.Wait()
		count := map[int]int{}
		for _, c := range codes {
			count[c]++
		}
		return count
	}
	for _, c := range []struct {
		name  string
		user  string
		prior int
	}{{"from zero", "alice", 0}, {"with failures", "alice", 4}, {"unknown user", "nobody", 0}} {
		t.Run(c.name, func(t *testing.T) {
			e := newAuthEnv(t)
			for range c.prior {
				e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic(c.user, "wrong"))
			}
			const n = 20
			want := 5 - c.prior
			if got := concurrent(t, e, n, c.user, "wrong"); got[http.StatusUnauthorized] != want || got[http.StatusTooManyRequests] != n-want {
				t.Errorf("status codes = %v, want %d 401 and %d 429", got, want, n-want)
			}
		})
	}
	t.Run("correct password", func(t *testing.T) {
		e := newAuthEnv(t)
		for range 4 {
			e.request(t, http.MethodGet, "/api/v2/secret/", "", "", basic("alice", "wrong"))
		}
		if got := concurrent(t, e, 8, "alice", "s3cret"); got[http.StatusOK] != 8 {
			t.Errorf("status codes = %v, want all 200", got)
		}
	})
}
