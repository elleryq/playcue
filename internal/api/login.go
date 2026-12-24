package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/elleryq/playcue/internal/api/gateway"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/settings"
)

// loginPrefixes 是提供 login/、logout/ 的前綴：AWX 的 /api/，以及 awxkit 以
// /api/controller/ 為 API base 時使用的路徑（ADR 0024）。
// gateway API 的 login/、logout/ 也使用同一套處理（ADR 0026）。
var loginPrefixes = []string{"/api/", "/api/controller/", gateway.Prefix}

// defaultNext 是沒有（或不接受）next 時轉址的目的地，與 AWX 的 logout 相同。
const defaultNext = "/api/"

// maxLoginBody 是登入請求內容的上限。
const maxLoginBody = 64 << 10

// loginHandler 提供 session 的登入與登出。這兩個不是 DRF 的 view，
// 不經過 endpoint 的驗證檢查（AWX 以 Django 的 LoginView／LogoutView 提供）。
type loginHandler struct {
	users    *identity.Service
	sessions *auth.Sessions
	settings *settings.Store
	csrf     *auth.CSRF
	limiter  *auth.Limiter
	logger   *slog.Logger
}

// login 以帳號密碼建立 session：POST 表單或 JSON 的 username、password、next。
// 成功時設定 cookie、更新 last_login，並 302 轉址到 next。
func (h *loginHandler) login(w http.ResponseWriter, r *http.Request) {
	// AAP 的 UI 登入前先 GET gateway 的 login/，要回 2xx（ADR 0026）。
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, gateway.Prefix) {
		w.Header().Set("Allow", "GET, POST")
		render.JSON(w, http.StatusOK, struct{}{})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		render.MethodNotAllowed(w, r)
		return
	}
	if !h.checkCSRF(w, r) {
		return
	}
	in, err := parseLogin(w, r)
	if err != nil {
		render.BadRequest(w, err.Error())
		return
	}
	ctx := r.Context()
	// Django 的 AuthenticationForm（UsernameField）以 NFKC 正規化帳號，與寫入時相同（#31）。Basic 驗證
	// 不正規化，同 DRF 的 BasicAuthentication。
	username := identity.NormalizeUsername(in.Username)
	var att *auth.Attempt
	if h.limiter != nil {
		// 鎖定中時回 429，不驗證密碼（ADR 0041）。
		att, err = h.limiter.Begin(ctx, auth.MethodSession, username, r.RemoteAddr)
		if ae, ok := errors.AsType[*auth.Error](err); ok {
			w.Header().Set("Retry-After", strconv.FormatInt(ae.RetryAfter, 10))
			render.JSON(w, ae.Status, render.Detail{Detail: ae.Detail})
			return
		}
		if err != nil {
			render.ServerError(w, r, h.logger, err)
			return
		}
	}
	u, version, err := h.users.AuthenticateVersion(ctx, username, in.Password)
	if errors.Is(err, identity.ErrInvalidCredentials) {
		if att != nil {
			if err := att.Fail(ctx); err != nil {
				render.ServerError(w, r, h.logger, err)
				return
			}
		}
		h.invalidCredentials(w, r, in.Username)
		return
	}
	if err != nil {
		render.ServerError(w, r, h.logger, err)
		return
	}
	if att != nil {
		if err := att.Succeed(ctx); err != nil {
			render.ServerError(w, r, h.logger, err)
			return
		}
	}
	age, err := auth.Age(ctx, h.settings)
	if err != nil {
		render.ServerError(w, r, h.logger, err)
		return
	}
	perUser, err := h.settings.Int(ctx, settings.SessionsPerUser)
	if err != nil {
		render.ServerError(w, r, h.logger, err)
		return
	}
	var limit *int64 // -1 表示不限制
	if perUser >= 0 {
		limit = &perUser
	}
	// 每次登入都換新的 session；舊 cookie 的 session 一併刪除，等同登出。
	var old string
	if c, err := r.Cookie(auth.CookieName); err == nil {
		old = c.Value
	}
	sess, err := h.sessions.Login(ctx, auth.LoginParams{
		UserID: u.ID, PasswordVersion: version, Age: age, Old: old, RemoteAddr: r.RemoteAddr, Limit: limit,
	})
	if errors.Is(err, identity.ErrInvalidCredentials) {
		// 驗證之後密碼被修改或使用者被刪除。
		h.invalidCredentials(w, r, in.Username)
		return
	}
	if err != nil {
		render.ServerError(w, r, h.logger, err)
		return
	}
	if err := h.users.RecordLogin(ctx, u.ID); err != nil {
		h.logger.WarnContext(ctx, "record last login", "user_id", u.ID, "error", err)
	}
	h.logger.InfoContext(ctx, "user logged in", "username", u.Username, "user_id", u.ID, "remote_addr", r.RemoteAddr)

	// withAuth 可能已經為舊的 session 重送 cookie，只留下新的。
	w.Header().Del("Set-Cookie")
	http.SetCookie(w, h.sessions.Cookie(sess))
	w.Header().Set("X-API-Session-Cookie-Name", auth.CookieName)
	http.Redirect(w, r, safeNext(in.Next), http.StatusFound)
}

// checkCSRF 檢查 CSRF，不通過時回 403、讀取設定失敗時回 500，回傳是否繼續。
func (h *loginHandler) checkCSRF(w http.ResponseWriter, r *http.Request) bool {
	err := h.csrf.Check(r)
	switch {
	case err == nil:
		return true
	case errors.Is(err, auth.ErrCSRF):
		render.Forbidden(w, auth.ErrCSRF.Detail)
	default:
		render.ServerError(w, r, h.logger, err)
	}
	return false
}

// invalidCredentials 記錄登入失敗並回 401。
func (h *loginHandler) invalidCredentials(w http.ResponseWriter, r *http.Request, username string) {
	if username != "" {
		h.logger.WarnContext(r.Context(), "authentication failed",
			"method", "login", "username", username, "remote_addr", r.RemoteAddr)
	}
	// 401 要帶 WWW-Authenticate（RFC 9110）；login 不是 endpoint，自行設定。
	w.Header().Set("WWW-Authenticate", challengeFor(r.URL.Path).Header)
	render.JSON(w, http.StatusUnauthorized, render.Detail{Detail: auth.ErrInvalidCredentials.Detail})
}

// logout 刪除 session 並讓 cookie 失效，再轉址到 next。與 AWX 相同接受 GET 與 POST。
// HEAD 是安全方法，不應改變狀態，因此不接受。
func (h *loginHandler) logout(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// CrossOriginProtection 不檢查 GET。登出會改變狀態，瀏覽器標示為跨站的
		// GET（例如其他網站的連結或圖片）不接受，避免被拿來強制登出。
		if crossSite(r) {
			render.Forbidden(w, auth.ErrCSRF.Detail)
			return
		}
	case http.MethodPost:
		if !h.checkCSRF(w, r) {
			return
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		render.MethodNotAllowed(w, r)
		return
	}
	ctx := r.Context()
	if c, err := r.Cookie(auth.CookieName); err == nil {
		if err := h.sessions.Logout(ctx, c.Value); err != nil {
			render.ServerError(w, r, h.logger, err)
			return
		}
	}
	if id := auth.FromContext(ctx).Identity; id != nil && id.Method == auth.MethodSession {
		h.logger.InfoContext(ctx, "user logged out", "username", id.User.Username, "user_id", id.User.ID)
	}
	// withAuth 可能已經為這個 session 重送延長的 cookie，只留下清除的 cookie。
	w.Header().Del("Set-Cookie")
	http.SetCookie(w, h.sessions.ClearCookie())
	http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusFound) //nolint:gosec // safeNext 只接受同站的路徑
}

// crossSite 回傳瀏覽器是否把請求標示為來自其他來源（Sec-Fetch-Site）。
// 直接輸入網址（none）與非瀏覽器的客戶端（沒有這個 header）不算。
func crossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return false
	}
	return true
}

type loginInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Next     string `json:"next"`
}

// parseLogin 讀取 JSON 或表單（application/x-www-form-urlencoded）的登入內容。
func parseLogin(w http.ResponseWriter, r *http.Request) (loginInput, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	var in loginInput
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == render.MediaTypeJSON {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return in, errors.New("JSON parse error")
		}
	} else {
		if err := r.ParseForm(); err != nil {
			return in, errors.New("form parse error")
		}
		in.Username, in.Password, in.Next = r.PostForm.Get("username"), r.PostForm.Get("password"), r.PostForm.Get("next")
	}
	// 內容沒有 next 時，兩種格式都改用 query string 的 next（與 Django 的 LoginView 相同）。
	if in.Next == "" {
		in.Next = r.URL.Query().Get("next")
	}
	return in, nil
}

// safeNext 回傳可以轉址的 next：只接受同站的絕對路徑，其他（包括 //host、
// 帶 scheme 或 host 的網址）一律改為 defaultNext，避免被用來轉址到其他網站。
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\x00\r\n\t") {
		return defaultNext
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return defaultNext
	}
	return next
}
