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

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

// authEnv 是以實際資料庫組成的 API handler，另外掛上需要驗證的測試 endpoint：
// /api/v2/secret/（GET、POST）與 /api/gateway/v1/secret/（GET）。
type authEnv struct {
	h        http.Handler
	users    *identity.Service
	settings *settings.Store
	sessions *auth.Sessions
	alice    identity.User
	log      *syncBuffer
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()
	ctx := t.Context()
	pool, err := store.Open(ctx, storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	e := &authEnv{log: &syncBuffer{}}
	logger := slog.New(slog.NewTextHandler(e.log, nil))
	e.settings = settings.NewStore(settings.NewDefaultRegistry(), pool, logger)
	fast := password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	e.users = identity.New(pool, password.New(fast, 0), logger)
	e.sessions = auth.NewSessions(pool, true)
	e.alice, err = e.users.CreateUser(ctx, nil, identity.User{Username: "alice"}, "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	whoami := func(w http.ResponseWriter, r *http.Request) {
		id := auth.FromContext(r.Context()).Identity
		render.JSON(w, http.StatusOK, map[string]string{"username": id.User.Username, "method": string(id.Method)})
	}
	e.h = newHandler(Options{Version: "1", Node: "n", Settings: e.settings, Users: e.users, Sessions: e.sessions, Logger: logger},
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

	// 其他 scheme 不是 Basic 的憑證，視為沒有憑證。
	if rec := e.request(t, http.MethodGet, "/api/v2/secret/", "", "", "Authorization: Bearer x"); detail(t, rec) != notProvided {
		t.Errorf("Bearer: %d %s", rec.Code, rec.Body)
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
	body, _ := json.Marshal(map[string]string{"username": "alice", "password": "s3cret"})
	rec = e.request(t, http.MethodPost, "/api/controller/login/", "application/json", string(body), cookie)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/api/" {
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
	// 直接輸入網址（Sec-Fetch-Site: none）可以登出。
	if rec := e.request(t, http.MethodGet, "/api/logout/", "", "", cookie, "Sec-Fetch-Site: none"); rec.Code != http.StatusFound {
		t.Errorf("direct navigation logout: %d", rec.Code)
	}
}

// 刪除使用者時 session 一併失效。
func TestSessionOfDeletedUser(t *testing.T) {
	e := newAuthEnv(t)
	cookie := e.login(t)
	if err := e.users.DeleteUser(t.Context(), e.alice.ID); err != nil {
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
