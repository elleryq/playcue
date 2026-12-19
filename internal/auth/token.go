package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// token 的 scope。write 包含 read。
const (
	ScopeRead  = "read"
	ScopeWrite = "write"
)

// TokenPrefix 是 token 開頭的固定字串，讓使用者與掃描外洩憑證的工具認得出來（ADR 0032）。
const TokenPrefix = "playcue_pat_" //nolint:gosec // 公開的固定字串，不是憑證

// lastUsedInterval：距離上次記錄少於這個時間時不更新 last_used，避免每個請求都寫入資料庫。
const lastUsedInterval = time.Minute

// tokenTextLen 是 rand.Text 的長度（base32，至少 128 位元的隨機值）。
var tokenTextLen = len(rand.Text())

// AccessToken 是一個 personal access token。不含 token 的值：它只在建立時由 Create 回傳一次。
type AccessToken struct {
	ID            int64      `db:"id"`
	UserID        int64      `db:"user_id"`
	ApplicationID *int64     `db:"application_id"`
	Description   string     `db:"description"`
	Scope         string     `db:"scope"`
	Expires       time.Time  `db:"expires"`
	LastUsed      *time.Time `db:"last_used"`
	Created       time.Time  `db:"created"`
	Modified      time.Time  `db:"modified"`
	CreatedByID   *int64     `db:"created_by_id"`
	ModifiedByID  *int64     `db:"modified_by_id"`
}

const accessTokenColumns = "{t}.id, {t}.user_id, {t}.application_id, {t}.description, {t}.scope, {t}.expires, {t}.last_used, " +
	"{t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id"

// TokenSchema 是 token 可以篩選、排序與搜尋的欄位。Type 是 AWX 的 type。
var TokenSchema = &query.Schema{
	Model: "OAuth2AccessToken", Type: "o_auth2_access_token", Table: "tokens {t}",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "token", Column: "{t}.token_hash", Type: query.String, Private: true},
		{Name: "description", Column: "{t}.description", Type: query.String},
		{Name: "scope", Column: "{t}.scope", Type: query.String},
		{Name: "application", Column: "{t}.application_id", Type: query.Ref},
		{Name: "expires", Column: "{t}.expires", Type: query.Time},
		{Name: "last_used", Column: "{t}.last_used", Type: query.Time},
		{Name: "created", Column: "{t}.created", Type: query.Time},
		{Name: "modified", Column: "{t}.modified", Type: query.Time},
		tokenUser("user", "user_id"),
		tokenUser("created_by", "created_by_id"),
		tokenUser("modified_by", "modified_by_id"),
	},
	Search: []string{"description"},
	Order:  []string{"id"},
}

func tokenUser(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: identity.UserSchema, From: "users {r}", Where: "{r}.id = {t}." + column},
	}
}

// ParseScope 檢查並正規化 scope：以空白分開的 read、write，不能重複或是空的。
func ParseScope(s string) (string, bool) {
	words := strings.Fields(s)
	for i, w := range words {
		if w != ScopeRead && w != ScopeWrite || slices.Contains(words[:i], w) {
			return "", false
		}
	}
	return strings.Join(words, " "), len(words) > 0
}

// tokenAudit 是 token 記錄在稽核紀錄的欄位。token 的值不能修改，也沒有列在這裡。
var tokenAudit = audit.Define(audit.TypeToken, []audit.Field[AccessToken]{
	{Name: "user", Get: func(t AccessToken) any { return t.UserID }},
	{Name: "description", Get: func(t AccessToken) any { return t.Description }},
	{Name: "scope", Get: func(t AccessToken) any { return t.Scope }},
	{Name: "expires", Get: func(t AccessToken) any { return t.Expires.UTC() }},
})

// recordToken 記錄 token 的變更。token 屬於使用者，不屬於任何組織：只有擁有者、superuser 與 Platform
// Auditor 看得到。
func recordToken(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, t AccessToken, changes audit.Changes) error {
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeToken, ID: t.ID, Name: t.Description},
		Subject: t.UserID, Changes: changes,
	})
}

// Tokens 存取存在 PostgreSQL 的 personal access token。可以同時在多個 goroutine 中使用。
type Tokens struct {
	conn     store.Conn
	q        *db.Queries
	settings *settings.Store
}

// NewTokens 建立 Tokens。st 提供有效期間（OAUTH2_PROVIDER），只在建立 token 時使用。
func NewTokens(conn store.Conn, st *settings.Store) *Tokens {
	return &Tokens{conn: conn, q: db.New(conn), settings: st}
}

// WithTx 回傳在交易 tx 中執行的 Tokens，例如重設密碼與撤銷 token 在同一個交易中。
func (t *Tokens) WithTx(tx pgx.Tx) *Tokens {
	return &Tokens{conn: tx, q: t.q.WithTx(tx), settings: t.settings}
}

// List 回傳符合查詢（以 TokenSchema 組成）的一頁 token，含還沒有刪除的過期 token。
func (t *Tokens) List(ctx context.Context, q *query.Query, limit, offset int) ([]AccessToken, error) {
	return store.List[AccessToken](ctx, t.conn, q, accessTokenColumns, limit, offset)
}

// Count 回傳符合查詢的 token 數。
func (t *Tokens) Count(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, t.conn, q)
}

// Create 為 owner 的使用者建立 token，回傳它的 id 與值。值只有這一次取得的機會，不可記錄。scope 必須是
// ParseScope 的結果。使用者就是建立的人。
//
// 在交易中先鎖住使用者，再以 Recheck 確認 owner 的憑證還有效：驗證之後密碼被重設或憑證被撤銷時，
// 不能再取得新的 token。使用者已經被刪除或憑證已經無效時回傳 core.ErrUnknownActor。
func (t *Tokens) Create(ctx context.Context, owner *Identity, scope, description string) (id int64, value string, err error) {
	opts, err := t.settings.Object(ctx, "OAUTH2_PROVIDER")
	if err != nil {
		return 0, "", err
	}
	age, _ := opts[settings.AccessTokenExpireSeconds].(float64) // 由設定的 Check 確認是範圍內的整數
	userID := owner.User.ID
	value = TokenPrefix + rand.Text()
	err = pgx.BeginFunc(ctx, t.conn, func(tx pgx.Tx) error {
		q := t.q.WithTx(tx)
		if err := lockTokenUser(ctx, q, userID); err != nil {
			return err
		}
		if err := Recheck(ctx, tx, owner); err != nil {
			return err
		}
		row, err := q.CreateToken(ctx, db.CreateTokenParams{
			TokenHash: keyHash(value), UserID: userID, Description: description, Scope: scope,
			AgeSeconds: int64(age), ActorID: &userID,
		})
		if err != nil {
			return tokenError(err)
		}
		id = row.ID
		created := AccessToken(row)
		return recordToken(ctx, tx, &userID, audit.Create, created, tokenAudit.Values(created))
	})
	if err != nil {
		return 0, "", err
	}
	return id, value, nil
}

// TokenChanges 是要修改的欄位；nil 表示不修改。
type TokenChanges struct {
	Description *string
	Scope       *string // ParseScope 的結果
}

// Update 修改 token。不存在時回傳 core.ErrNotFound；actor 已經被刪除時回傳 core.ErrUnknownActor。
//
// 先鎖住 actor 再修改 token：重設密碼的交易先鎖住使用者（含 actor）、再刪除 token，順序相反時
// modified_by 的外鍵檢查會與它 deadlock。
func (t *Tokens) Update(ctx context.Context, actor *int64, id int64, c TokenChanges) error {
	return pgx.BeginFunc(ctx, t.conn, func(tx pgx.Tx) error {
		q := t.q.WithTx(tx)
		if actor != nil {
			if err := lockTokenUser(ctx, q, *actor); err != nil {
				return err
			}
		}
		before, err := q.LockTokenForUpdate(ctx, id)
		if err != nil {
			return tokenNotFound(err)
		}
		after, err := q.UpdateToken(ctx, db.UpdateTokenParams{ID: id, Description: c.Description, Scope: c.Scope, ActorID: actor})
		if err != nil {
			return tokenError(tokenNotFound(err))
		}
		changes := tokenAudit.Diff(AccessToken(before), AccessToken(after))
		if len(changes) == 0 {
			return nil
		}
		return recordToken(ctx, tx, actor, audit.Update, AccessToken(after), changes)
	})
}

// Delete 刪除（撤銷）token。不存在時回傳 core.ErrNotFound。
func (t *Tokens) Delete(ctx context.Context, actor *int64, id int64) error {
	return pgx.BeginFunc(ctx, t.conn, func(tx pgx.Tx) error {
		row, err := t.q.WithTx(tx).DeleteToken(ctx, id)
		if err != nil {
			return tokenNotFound(err)
		}
		deleted := AccessToken(row)
		return recordToken(ctx, tx, actor, audit.Delete, deleted, tokenAudit.Values(deleted))
	})
}

// DeleteUser 刪除（撤銷）使用者所有的 token，各有一筆稽核紀錄，回傳刪除的數量。在交易中要先鎖住使用者。
func (t *Tokens) DeleteUser(ctx context.Context, actor *int64, userID int64) (int64, error) {
	var n int64
	err := pgx.BeginFunc(ctx, t.conn, func(tx pgx.Tx) error {
		rows, err := t.q.WithTx(tx).DeleteUserTokens(ctx, userID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			deleted := AccessToken(row)
			if err := recordToken(ctx, tx, actor, audit.Delete, deleted, tokenAudit.Values(deleted)); err != nil {
				return err
			}
		}
		n = int64(len(rows))
		return nil
	})
	return n, err
}

// lockTokenUser 在交易中以 FOR SHARE 鎖住使用者；不存在時回傳 core.ErrUnknownActor。
func lockTokenUser(ctx context.Context, q *db.Queries, userID int64) error {
	_, err := q.LockTokenUser(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrUnknownActor
	}
	return err
}

// tokenNotFound 把「沒有資料列」轉成 core.ErrNotFound。
func tokenNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrNotFound
	}
	return err
}

// tokenError 把使用者已經被刪除的外鍵錯誤轉成 core.ErrUnknownActor。err 為 nil 時回傳 nil。
func tokenError(err error) error {
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == "23503" &&
		(pe.ConstraintName == "tokens_user_id_fkey" || core.IsActorConstraint(pe.ConstraintName)) {
		return core.ErrUnknownActor
	}
	return err
}

// DeleteExpired 刪除已過期的 token，回傳刪除的數量。
func (t *Tokens) DeleteExpired(ctx context.Context) (int64, error) {
	return t.q.DeleteExpiredTokens(ctx)
}

// RunCleanup 每隔 interval 刪除過期的 token，直到 ctx 取消（由 worker 角色執行，ADR 0008）。
// 失敗只記錄，下一輪再試。
func (t *Tokens) RunCleanup(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	runCleanup(ctx, interval, logger, "tokens", t.DeleteExpired)
}

// TokenIdentity 是驗證時使用的 token，不含它的值。
type TokenIdentity struct {
	ID    int64
	Scope string
}

// TokenAuth 是 personal access token 的驗證器：Authorization: Bearer <token>。
// 不檢查 CSRF、不建立 session、不更新使用者的 last_login；更新 token 的 last_used。
type TokenAuth struct {
	Tokens *Tokens
	Users  *identity.Service
	Logger *slog.Logger
}

// Authenticate 實作 Authenticator。
func (a *TokenAuth) Authenticate(r *http.Request) (*Identity, error) {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) == 0 || !strings.EqualFold(fields[0], "bearer") {
		return nil, nil
	}
	switch {
	case len(fields) == 1:
		return nil, failed(msgTokenNoCredentials)
	case len(fields) > 2:
		return nil, failed(msgTokenContainsSpaces)
	}
	id, err := a.lookup(r.Context(), fields[1])
	if errors.Is(err, core.ErrNotFound) {
		if a.Logger != nil {
			a.Logger.WarnContext(r.Context(), "authentication failed", "method", string(MethodToken), "remote_addr", r.RemoteAddr)
		}
		return nil, ErrInvalidToken
	}
	return id, err
}

// lookup 找出 value 對應的使用者與 token；不存在、已過期或格式不正確時回傳 core.ErrNotFound。
func (a *TokenAuth) lookup(ctx context.Context, value string) (*Identity, error) {
	// 格式不對的不必查詢資料庫。
	if text, ok := strings.CutPrefix(value, TokenPrefix); !ok || len(text) != tokenTextLen {
		return nil, core.ErrNotFound
	}
	stale := int64(lastUsedInterval / time.Second)
	row, err := a.Tokens.q.GetValidToken(ctx, db.GetValidTokenParams{TokenHash: keyHash(value), StaleSeconds: stale})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u, err := a.Users.GetUser(ctx, row.UserID)
	if err != nil {
		return nil, err // 使用者在這之間被刪除時是 core.ErrNotFound，token 也已經刪除
	}
	if row.Stale {
		if err := a.Tokens.q.TouchToken(ctx, db.TouchTokenParams{ID: row.ID, StaleSeconds: stale}); err != nil {
			return nil, err
		}
	}
	return &Identity{User: u, Method: MethodToken, Token: &TokenIdentity{ID: row.ID, Scope: row.Scope}}, nil
}
