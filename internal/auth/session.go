package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store/db"
)

// CookieName 是 session cookie 的名稱。登入的回應以 X-API-Session-Cookie-Name 告知客戶端。
const CookieName = "playcue_sessionid"

// refreshMargin：剩餘時間少於閒置逾時減去這個值時才延長，避免每個請求都寫入資料庫。
const refreshMargin = time.Minute

// tokenLen 是 token 的位元組數，cookie 中以 base64url（不補 =）編碼。
const tokenLen = 32

var tokenEncoding = base64.RawURLEncoding

// Session 是一個登入 session。
type Session struct {
	Token   string // cookie 的值；資料庫只存它的 SHA-256
	Expires time.Time
	Age     time.Duration // 閒置逾時（SESSION_COOKIE_AGE）
	// Refreshed 表示這次延長了到期時間，回應要重送 cookie。
	Refreshed bool
}

// Sessions 存取存在 PostgreSQL 的 session。可以同時在多個 goroutine 中使用。
type Sessions struct {
	q      *db.Queries
	secure bool
}

// NewSessions 建立 Sessions。secure 決定 cookie 是否帶 Secure 屬性。
func NewSessions(conn db.DBTX, secure bool) *Sessions {
	return &Sessions{q: db.New(conn), secure: secure}
}

// Age 回傳執行期設定 SESSION_COOKIE_AGE（閒置逾時）。
func Age(ctx context.Context, s *settings.Store) (time.Duration, error) {
	secs, err := s.Int(ctx, "SESSION_COOKIE_AGE")
	if err != nil {
		return 0, err
	}
	return time.Duration(secs) * time.Second, nil
}

// Create 為使用者建立新的 session。
func (s *Sessions) Create(ctx context.Context, userID int64, age time.Duration) (*Session, error) {
	b := make([]byte, tokenLen)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	token := tokenEncoding.EncodeToString(b)
	expires, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		KeyHash: keyHash(token), UserID: userID, AgeSeconds: int64(age / time.Second),
	})
	if err != nil {
		return nil, err
	}
	return &Session{Token: token, Expires: expires, Age: age, Refreshed: true}, nil
}

// errNoSession 表示 token 不是有效的 session（不存在、已過期或格式不正確）。
var errNoSession = errors.New("no valid session")

// lookup 回傳 token 對應的使用者與 session；需要時延長到期時間。
// 閒置逾時被調短時，到期時間也跟著縮短。
func (s *Sessions) lookup(ctx context.Context, token string, age time.Duration) (int64, *Session, error) {
	if !validToken(token) {
		return 0, nil, errNoSession
	}
	hash := keyHash(token)
	row, err := s.q.GetSession(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, errNoSession
	}
	if err != nil {
		return 0, nil, err
	}
	sess := &Session{Token: token, Expires: row.Expires, Age: age}
	if remaining := time.Until(row.Expires); remaining < age-refreshMargin || remaining > age {
		expires, err := s.q.TouchSession(ctx, db.TouchSessionParams{KeyHash: hash, AgeSeconds: int64(age / time.Second)})
		if errors.Is(err, pgx.ErrNoRows) {
			// 查詢之後剛好過期或被刪除。
			return 0, nil, errNoSession
		}
		if err != nil {
			return 0, nil, err
		}
		sess.Expires, sess.Refreshed = expires, true
	}
	return row.UserID, sess, nil
}

// Delete 刪除 token 對應的 session；不存在時不視為錯誤。
func (s *Sessions) Delete(ctx context.Context, token string) error {
	if !validToken(token) {
		return nil
	}
	_, err := s.q.DeleteSession(ctx, keyHash(token))
	return err
}

// DeleteUser 刪除使用者所有的 session（例如修改密碼後），回傳刪除的數量。
func (s *Sessions) DeleteUser(ctx context.Context, userID int64) (int64, error) {
	return s.q.DeleteUserSessions(ctx, userID)
}

// DeleteExpired 刪除已過期的 session，回傳刪除的數量。
func (s *Sessions) DeleteExpired(ctx context.Context) (int64, error) {
	return s.q.DeleteExpiredSessions(ctx)
}

// RunCleanup 每隔 interval 刪除過期的 session，直到 ctx 取消（由 worker 角色執行，ADR 0008）。
// 失敗只記錄，下一輪再試。
func (s *Sessions) RunCleanup(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		n, err := s.DeleteExpired(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			logger.WarnContext(ctx, "delete expired sessions", "error", err)
		case n > 0:
			logger.DebugContext(ctx, "deleted expired sessions", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Cookie 回傳設定 session 的 cookie。
func (s *Sessions) Cookie(sess *Session) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // Secure 預設開啟，只有以 HTTP 測試時由啟動設定關閉（ADR 0024）
		Name: CookieName, Value: sess.Token, Path: "/",
		MaxAge: int(sess.Age / time.Second), HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	}
}

// ClearCookie 回傳讓 session cookie 失效的 cookie。
func (s *Sessions) ClearCookie() *http.Cookie {
	return &http.Cookie{ //nolint:gosec // 同 Cookie
		Name: CookieName, Value: "", Path: "/",
		MaxAge: -1, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	}
}

func keyHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// validToken 檢查 token 的格式，格式不對的不必查詢資料庫。
func validToken(token string) bool {
	if len(token) != tokenEncoding.EncodedLen(tokenLen) {
		return false
	}
	_, err := tokenEncoding.DecodeString(token)
	return err == nil
}

// SessionAuth 是 session 驗證器：cookie 對應到有效的 session 時驗證成功，並延長閒置逾時。
// 無效或過期的 session 視為沒有憑證（與 DRF 相同）。
// 寫入請求要通過 CSRF 檢查，失敗時回傳 ErrCSRF。
type SessionAuth struct {
	Sessions *Sessions
	Users    *identity.Service
	Settings *settings.Store
	CSRF     *http.CrossOriginProtection
}

// Authenticate 實作 Authenticator。
func (a *SessionAuth) Authenticate(r *http.Request) (*Identity, error) {
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		return nil, nil
	}
	ctx := r.Context()
	age, err := Age(ctx, a.Settings)
	if err != nil {
		return nil, err
	}
	userID, sess, err := a.Sessions.lookup(ctx, c.Value, age)
	if errors.Is(err, errNoSession) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u, err := a.Users.GetUser(ctx, userID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := a.CSRF.Check(r); err != nil {
		return nil, ErrCSRF
	}
	return &Identity{User: u, Method: MethodSession, Session: sess}, nil
}
