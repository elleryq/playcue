package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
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
//
// Token 是登入憑證：String 與 LogValue 都不輸出它，避免 Identity 被記錄時寫進 log。
type Session struct {
	Token   string // cookie 的值；資料庫只存它的 SHA-256
	Expires time.Time
	// Remaining 是讀取或延長當下的剩餘時間，以資料庫的時間計算（各節點的時鐘可能與資料庫不同）。
	Remaining time.Duration
	Age       time.Duration // 閒置逾時（SESSION_COOKIE_AGE）
	// Refreshed 表示這次延長了到期時間，回應要重送 cookie。
	Refreshed bool

	stale       bool // lookup 判斷需要延長或縮短，由 refresh 處理
	overAge     bool // 到期時間超過閒置逾時（逾時被調短）
	shortenOnly bool // refresh 只縮短、不延長（SessionAuth.NoRefresh）
}

// String 實作 fmt.Stringer，不含 token。
func (s *Session) String() string {
	return fmt.Sprintf("Session{Expires:%s Age:%s Refreshed:%t}", s.Expires.Format(time.RFC3339), s.Age, s.Refreshed)
}

// GoString 實作 fmt.GoStringer（%#v），不含 token。
func (s *Session) GoString() string { return s.String() }

// LogValue 實作 slog.LogValuer，不含 token。
func (s *Session) LogValue() slog.Value {
	return slog.GroupValue(slog.Time("expires", s.Expires), slog.Duration("age", s.Age), slog.Bool("refreshed", s.Refreshed))
}

// Sessions 存取存在 PostgreSQL 的 session。可以同時在多個 goroutine 中使用。
type Sessions struct {
	conn   store.Conn
	q      *db.Queries
	secure bool
}

// NewSessions 建立 Sessions。secure 決定 cookie 是否帶 Secure 屬性。
func NewSessions(conn store.Conn, secure bool) *Sessions {
	return &Sessions{conn: conn, q: db.New(conn), secure: secure}
}

// WithTx 回傳在交易 tx 中執行的 Sessions，例如修改密碼與刪除 session 在同一個交易中。
func (s *Sessions) WithTx(tx pgx.Tx) *Sessions {
	c := *s
	c.conn = tx
	c.q = s.q.WithTx(tx)
	return &c
}

// Age 回傳執行期設定 SESSION_COOKIE_AGE（閒置逾時）。
func Age(ctx context.Context, s *settings.Store) (time.Duration, error) {
	secs, err := s.Int(ctx, "SESSION_COOKIE_AGE")
	if err != nil {
		return 0, err
	}
	return ageFromSeconds(secs), nil
}

// maxAgeSeconds 是 time.Duration 能表示的最大秒數（約 292 年）。
// SESSION_COOKIE_AGE 的上限沿用 AWX 的 3e10 秒，超過這個值時以此為準，避免溢位。
const maxAgeSeconds = math.MaxInt64 / int64(time.Second)

func ageFromSeconds(secs int64) time.Duration {
	return time.Duration(min(secs, maxAgeSeconds)) * time.Second
}

// LoginParams 是 Sessions.Login 的參數。
type LoginParams struct {
	UserID          int64
	PasswordVersion int64         // 通過驗證的密碼的版本（identity.AuthenticateVersion）
	Age             time.Duration // 閒置逾時
	Old             string        // 請求原本帶的 cookie，它的 session 會刪除；沒有時為空字串
	RemoteAddr      string        // 稽核紀錄中的來源位址
	// Limit 是使用者同時有效的 session 數上限（SESSIONS_PER_USER）；超過時刪除最舊的，nil 表示不限制
	// （設定為 -1 時）。同 AWX，0 會連新的 session 一起刪除。
	Limit *int64
}

// Login 為使用者建立新的 session，並刪除 p.Old 的 session 與超過 p.Limit 的舊 session。這些與稽核紀錄在
// 同一個交易中。
//
// 先以 FOR SHARE 鎖住使用者，再確認密碼的版本：驗證之後密碼被重設時，重設已經刪除現有的 session，不能再以
// 舊密碼建立新的。密碼已經被修改或使用者已經被刪除時回傳 identity.ErrInvalidCredentials，不留下 session 與紀錄。
// 鎖的順序是使用者、session，與修改密碼時相同。p.Old 屬於別人時沒有鎖住那個使用者：同時刪除他，而 p.UserID
// 由他建立或修改過時，外鍵的 SET NULL 要等這裡的鎖，極少數情況會 deadlock，其中一個請求回 500，重試即可。
func (s *Sessions) Login(ctx context.Context, p LoginParams) (*Session, error) {
	var sess *Session
	err := pgx.BeginFunc(ctx, s.conn, func(tx pgx.Tx) error {
		txs := s.WithTx(tx)
		if err := txs.checkPassword(ctx, p.UserID, p.PasswordVersion, p.Limit != nil); err != nil {
			return err
		}
		var err error
		if sess, err = txs.create(ctx, p.UserID, p.Age); err != nil {
			return err
		}
		if err := recordSession(ctx, tx, audit.Create, p.UserID, audit.Changes{"remote_addr": p.RemoteAddr}); err != nil {
			return err
		}
		if err := txs.Logout(ctx, p.Old); err != nil {
			return err
		}
		if p.Limit == nil {
			return nil
		}
		// 同 AWX：新的 session 建立之後刪除超過上限的舊 session，不記錄（與修改密碼時刪除 session 相同）。
		_, err = txs.q.DeleteSessionsOverLimit(ctx, db.DeleteSessionsOverLimitParams{UserID: p.UserID, Current: keyHash(sess.Token), Keep: *p.Limit})
		return err
	})
	if err != nil {
		return nil, err
	}
	return sess, nil
}

// checkPassword 在交易中鎖住使用者，確認密碼的版本仍是 version；不是或使用者不存在時回傳
// identity.ErrInvalidCredentials。serialize 為 true 時（有 session 數上限）以 FOR NO KEY UPDATE 鎖住，
// 同一個使用者的登入依序執行（ADR 0040），否則以 FOR SHARE。
func (s *Sessions) checkPassword(ctx context.Context, userID, version int64, serialize bool) error {
	var err error
	if serialize {
		_, err = s.q.LockUserForLogin(ctx, userID)
	} else {
		_, err = s.q.ShareLockUser(ctx, userID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.ErrInvalidCredentials
	}
	if err != nil {
		return err
	}
	same, err := samePassword(ctx, s.q, userID, version)
	if err == nil && !same {
		return identity.ErrInvalidCredentials
	}
	return err
}

// recordSession 記錄登入與登出。操作者與所屬的使用者都是 session 的使用者。
func recordSession(ctx context.Context, tx pgx.Tx, op audit.Operation, userID int64, changes audit.Changes) error {
	return audit.Record(ctx, tx, &userID, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeSession}, Subject: userID, Changes: changes,
	})
}

// create 為使用者建立新的 session，不記錄。
func (s *Sessions) create(ctx context.Context, userID int64, age time.Duration) (*Session, error) {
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
	return &Session{Token: token, Expires: expires, Remaining: age, Age: age, Refreshed: true}, nil
}

// errNoSession 表示 token 不是有效的 session（不存在、已過期或格式不正確）。
var errNoSession = errors.New("no valid session")

// lookup 回傳 token 對應的使用者與 session，不寫入資料庫。是否需要延長由資料庫依
// 自己的時間判斷，記在 session 中，由 refresh 延長。
func (s *Sessions) lookup(ctx context.Context, token string, age time.Duration) (int64, *Session, error) {
	if !validToken(token) {
		return 0, nil, errNoSession
	}
	ageSecs := int64(age / time.Second)
	row, err := s.q.GetSession(ctx, db.GetSessionParams{
		KeyHash: keyHash(token), AgeSeconds: ageSecs, RefreshBelowSeconds: ageSecs - int64(refreshMargin/time.Second),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, errNoSession
	}
	if err != nil {
		return 0, nil, err
	}
	return row.UserID, &Session{
		Token: token, Expires: row.Expires, Remaining: secondsToDuration(row.RemainingSeconds), Age: age,
		stale: row.Idle || row.OverAge, overAge: row.OverAge,
	}, nil
}

// refresh 在 lookup 判斷需要時延長到期時間：剩餘時間少於閒置逾時減 refreshMargin，
// 或閒置逾時被調短而超過逾時。session 在這之間過期或被刪除時回傳 errNoSession。
func (s *Sessions) refresh(ctx context.Context, sess *Session) error {
	if !sess.stale {
		return nil
	}
	if sess.shortenOnly {
		row, err := s.q.ShortenSession(ctx, db.ShortenSessionParams{KeyHash: keyHash(sess.Token), AgeSeconds: int64(sess.Age / time.Second)})
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoSession
		}
		if err != nil {
			return err
		}
		sess.Expires, sess.Remaining, sess.Refreshed, sess.stale, sess.overAge = row.Expires, secondsToDuration(row.RemainingSeconds), true, false, false
		return nil
	}
	expires, err := s.q.TouchSession(ctx, db.TouchSessionParams{KeyHash: keyHash(sess.Token), AgeSeconds: int64(sess.Age / time.Second)})
	if errors.Is(err, pgx.ErrNoRows) {
		return errNoSession
	}
	if err != nil {
		return err
	}
	// TouchSession 以 now() + 逾時寫入，剩餘時間就是逾時。
	sess.Expires, sess.Remaining, sess.Refreshed, sess.stale, sess.overAge = expires, sess.Age, true, false, false
	return nil
}

// secondsToDuration 把資料庫算出的秒數轉成 time.Duration，超過能表示的範圍時以上限為準
// （例如手動改成很久以後的 expires）。
func secondsToDuration(secs float64) time.Duration {
	return time.Duration(min(secs, float64(maxAgeSeconds)) * float64(time.Second))
}

// Extend 延長 session 的到期時間（不論剩餘時間），例如 gateway API 的 POST session/。
// session 在這之間過期或被刪除時回傳 core.ErrNotFound。
func (s *Sessions) Extend(ctx context.Context, sess *Session) error {
	sess.stale = true
	err := s.refresh(ctx, sess)
	if errors.Is(err, errNoSession) {
		return core.ErrNotFound
	}
	return err
}

// Logout 刪除 token 對應的 session 並記錄登出。session 不存在時不視為錯誤；已經過期的 session 仍會刪除，
// 但不算登出，不記錄。
func (s *Sessions) Logout(ctx context.Context, token string) error {
	if !validToken(token) {
		return nil
	}
	return pgx.BeginFunc(ctx, s.conn, func(tx pgx.Tx) error {
		row, err := s.q.WithTx(tx).DeleteSession(ctx, keyHash(token))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || !row.Valid {
			return err
		}
		return recordSession(ctx, tx, audit.Delete, row.UserID, nil)
	})
}

// DeleteUser 刪除使用者所有的 session（例如修改密碼後），回傳刪除的數量。不個別記錄：修改密碼的紀錄已經包含。
func (s *Sessions) DeleteUser(ctx context.Context, userID int64) (int64, error) {
	return s.q.DeleteUserSessions(ctx, userID)
}

// DeleteOtherUser 刪除使用者除了 keep（目前請求的 session）以外所有的 session，回傳刪除的數量。
// keep 為 nil 時刪除全部（同 DeleteUser）。用於修改密碼（ADR 0026）。
func (s *Sessions) DeleteOtherUser(ctx context.Context, userID int64, keep *Session) (int64, error) {
	if keep == nil {
		return s.DeleteUser(ctx, userID)
	}
	return s.q.DeleteOtherUserSessions(ctx, db.DeleteOtherUserSessionsParams{UserID: userID, KeyHash: keyHash(keep.Token)})
}

// DeleteExpired 分批刪除已過期的 session，回傳刪除的數量。其他副本正在清理時停止，由它繼續。
func (s *Sessions) DeleteExpired(ctx context.Context) (int64, error) {
	return deleteExpired(ctx, s.conn, sessionCleanupLockID, func(q *db.Queries, batch int32) (int64, error) {
		return q.DeleteExpiredSessions(ctx, batch)
	})
}

// RunCleanup 每隔 interval 刪除過期的 session，直到 ctx 取消（由 worker 角色執行，ADR 0008）。
// 失敗只記錄，下一輪再試。
func (s *Sessions) RunCleanup(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	runCleanup(ctx, interval, logger, "sessions", s.DeleteExpired)
}

const (
	// 清理過期的 session、token 時取得的 advisory lock，不可與 store 的 migration、audit 的清理相同。
	sessionCleanupLockID int64 = 0x706c61797365 // "playse"
	tokenCleanupLockID   int64 = 0x706c6179746b // "playtk"
	// cleanupBatch 是每個交易刪除的筆數，避免一次刪除大量資料而長時間持有鎖、產生大量 WAL。
	cleanupBatch = 1000
)

// deleteExpired 以多個交易分批刪除（每批 cleanupBatch 筆，remove 回傳刪除的數量），直到不足一批。
// 每個交易先以 advisory lock 確認沒有其他副本正在清理，有的話停止（#34）。被其他交易鎖住的資料列
// 略過，留到下一輪。conn 是 pgx.Tx 時每批是 savepoint，所有批次與鎖都到外層交易結束才放開，
// 分批沒有效果；定期清理以連線池呼叫。中途失敗時回傳已經刪除（commit）的數量與錯誤。
func deleteExpired(ctx context.Context, conn store.Conn, lockID int64, remove func(q *db.Queries, batch int32) (int64, error)) (int64, error) {
	var total int64
	for {
		var n int64
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			q := db.New(tx)
			ok, err := q.TryAdvisoryXactLock(ctx, lockID)
			if err != nil || !ok {
				return err
			}
			n, err = remove(q, cleanupBatch)
			return err
		})
		if err != nil {
			return total, err
		}
		total += n
		if n < cleanupBatch {
			return total, nil
		}
	}
}

// runCleanup 每隔 interval 呼叫 remove（回傳刪除的數量），直到 ctx 取消；what 是 log 中的名稱。
func runCleanup(ctx context.Context, interval time.Duration, logger *slog.Logger, what string, remove func(context.Context) (int64, error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		n, err := remove(ctx)
		if err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "delete expired "+what, "error", err)
		}
		// 分批刪除：失敗之前的批次已經 commit，也要記錄。
		if n > 0 {
			logger.DebugContext(ctx, "deleted expired "+what, "count", n)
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
	CSRF     *CSRF
	// NoRefresh 回傳 true 的請求不延長 session，例如查詢剩餘時間的 GET session/
	// （客戶端定期輪詢，若延長就永遠不會閒置逾時，ADR 0026）。nil 表示一律延長。
	// 逾時被調短而到期時間超過新的逾時時仍然縮短，回報的剩餘時間不會大於逾時。
	NoRefresh func(*http.Request) bool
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
	// CSRF 在延長之前檢查：被拒絕的請求不延長 session。
	if err := a.CSRF.Check(r); err != nil {
		return nil, err
	}
	if a.NoRefresh != nil && a.NoRefresh(r) {
		sess.stale, sess.shortenOnly = sess.overAge, true
	}
	err = a.Sessions.refresh(ctx, sess)
	if errors.Is(err, errNoSession) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &Identity{User: u, Method: MethodSession, Session: sess}, nil
}
