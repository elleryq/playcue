// Package apitest 是 API 測試共用的環境：以實際資料庫組成的 API handler、一組使用者與送出請求的
// 輔助函式。只給測試使用。
package apitest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/api"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

// Password 是 Env 建立的使用者的密碼。
const Password = "s3cret"

// Env 是以實際資料庫組成的 API handler 與一組使用者：
//
//   - Super：superuser。
//   - Auditor：Platform Auditor。
//   - AdminA：組織 A 的 Organization Admin。
//   - MemberA：組織 A 的 Organization Member。
//   - Outsider：沒有任何角色。
type Env struct {
	T    *testing.T
	H    http.Handler
	URL  string // 資料庫的連線字串
	Pool *pgxpool.Pool
	IDs  *identity.Service
	RBAC *rbac.Service
	// Credentials 使用固定的測試金鑰。
	Credentials *credential.Service
	// Settings 是執行期設定；handler 每次都從資料庫讀取，修改後立即生效。
	Settings *settings.Store

	OrgA, OrgB                                identity.Organization
	Super, Auditor, AdminA, MemberA, Outsider identity.User
}

// New 建立測試專用的資料庫與 Env；沒有設定 PLAYCUE_TEST_DATABASE_URL 時略過測試。
func New(t *testing.T) *Env {
	t.Helper()
	pool := migrated.NewPool(t)
	e := &Env{T: t, URL: pool.Config().ConnString(), Pool: pool}
	if err := secret.RegisterKeys(t.Context(), pool, testKeys(t)); err != nil {
		t.Fatal(err)
	}
	e.Credentials = credential.New(pool, testKeys(t))
	e.H = e.Handler(pool)
	e.IDs = NewIdentity(pool)
	e.Settings = settings.NewStore(settings.NewDefaultRegistry(), pool, nil, slog.New(slog.DiscardHandler))
	e.RBAC = rbac.New(pool, e.Settings)
	e.OrgA, e.OrgB = e.Org("A"), e.Org("B")
	e.Super = e.User("super", true)
	e.Auditor = e.User("auditor", false)
	e.AdminA = e.User("adminA", false)
	e.MemberA = e.User("memberA", false)
	e.Outsider = e.User("outsider", false)
	e.Assign(rbac.PlatformAuditor, e.Auditor, nil)
	e.Assign(rbac.OrganizationAdmin, e.AdminA, &e.OrgA.ID)
	e.Assign(rbac.OrganizationMember, e.MemberA, &e.OrgA.ID)
	return e
}

func testKeys(t *testing.T) *secret.Keyring {
	t.Helper()
	k, err := secret.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// NewIdentity 建立以快速雜湊參數計算密碼的 identity.Service。
func NewIdentity(pool *pgxpool.Pool) *identity.Service {
	fast := password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	return identity.New(pool, password.New(fast, 0), slog.New(slog.DiscardHandler))
}

// Handler 以 pool 組成 API handler。
func (e *Env) Handler(pool *pgxpool.Pool) http.Handler {
	logger := slog.New(slog.DiscardHandler)
	st := settings.NewStore(settings.NewDefaultRegistry(), pool, nil, logger)
	creds := credential.New(pool, testKeys(e.T))
	return api.NewHandler(api.Options{
		Version: "1", Node: "n", Settings: st, Users: NewIdentity(pool), RBAC: rbac.New(pool, st),
		Sessions: auth.NewSessions(pool, true), Tokens: auth.NewTokens(pool, st), Credentials: creds,
		Inventories: inventory.New(pool), Environments: executionenv.New(pool, creds, st), Projects: project.New(pool),
		JobTemplates:  jobtemplate.New(pool, testKeys(e.T), st),
		AdHocCommands: adhoc.New(pool, testKeys(e.T), st),
		Limiter:       auth.NewLimiter(pool, logger), DB: pool, Logger: logger,
	})
}

// User 建立使用者，密碼為 Password。
func (e *Env) User(name string, superuser bool) identity.User {
	e.T.Helper()
	u, err := e.IDs.CreateUser(e.T.Context(), nil, identity.User{Username: name, IsSuperuser: superuser}, Password)
	if err != nil {
		e.T.Fatal(err)
	}
	return u
}

// Org 建立組織。
func (e *Env) Org(name string) identity.Organization {
	e.T.Helper()
	o, err := e.IDs.CreateOrganization(e.T.Context(), nil, identity.Organization{Name: name})
	if err != nil {
		e.T.Fatal(err)
	}
	return o
}

// Team 在組織中建立團隊。
func (e *Env) Team(name string, org identity.Organization) identity.Team {
	e.T.Helper()
	tm, err := e.IDs.CreateTeam(e.T.Context(), nil, identity.Team{Name: name, OrganizationID: org.ID})
	if err != nil {
		e.T.Fatal(err)
	}
	return tm
}

// Assign 把名稱為 role 的角色指派給使用者；obj 是物件的 id，全域角色為 nil。
func (e *Env) Assign(role string, u identity.User, obj *int64) {
	e.T.Helper()
	rd, err := e.RBAC.GetRoleDefinitionByName(e.T.Context(), role)
	if err != nil {
		e.T.Fatal(err)
	}
	if _, err := e.RBAC.AssignUser(e.T.Context(), nil, rd.ID, u.ID, obj); err != nil {
		e.T.Fatal(err)
	}
}

// Setting 修改執行期設定。
func (e *Env) Setting(key string, v any) {
	e.T.Helper()
	if err := e.Settings.Set(e.T.Context(), map[string]json.RawMessage{key: MustJSON(e.T, v)}); err != nil {
		e.T.Fatal(err)
	}
}

// Do 以 u 的 Basic 驗證送出請求（u 為 nil 時不帶憑證）；headers 的格式為 "Name: value"。
func (e *Env) Do(u *identity.User, method, path string, body any, headers ...string) *httptest.ResponseRecorder {
	e.T.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.T.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequestWithContext(e.T.Context(), method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if u != nil {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.Username+":"+Password)))
	}
	for _, h := range headers {
		k, v, _ := strings.Cut(h, ": ")
		req.Header.Add(k, v)
	}
	rec := httptest.NewRecorder()
	e.H.ServeHTTP(rec, req)
	return rec
}

// Async 在背景送出請求。
func (e *Env) Async(u *identity.User, method, path string, body any, headers ...string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- e.Do(u, method, path, body, headers...) }()
	return done
}

// Await 等待 Async 的結果；請求卡住時很快失敗，不等到 go test 的逾時。
func (e *Env) Await(done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	e.T.Helper()
	select {
	case rec := <-done:
		return rec
	case <-time.After(10 * time.Second):
		e.T.Fatal("request did not finish")
		return nil
	}
}

// WaitForLockWaiters 等到有 n 個連線在等鎖（SELECT ... FOR UPDATE 等，也包含修改與刪除資料列）。
func (e *Env) WaitForLockWaiters(n int) {
	e.T.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var got int
		err := e.Pool.QueryRow(e.T.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			AND wait_event_type = 'Lock'`).Scan(&got)
		if err != nil {
			e.T.Fatal(err)
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			e.T.Fatalf("%d requests waiting for a lock, want %d", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// LockUsers 在另一個交易中鎖住使用者，回傳放開鎖（commit）的函式。
func (e *Env) LockUsers(ids ...int64) (release func()) {
	e.T.Helper()
	ctx := e.T.Context()
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		e.T.Fatal(err)
	}
	e.T.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = ANY ($1) FOR UPDATE", ids); err != nil {
		e.T.Fatal(err)
	}
	return func() {
		if err := tx.Commit(ctx); err != nil {
			e.T.Fatal(err)
		}
	}
}

// Want 確認狀態碼，並回傳解析後的內容。
func Want(t *testing.T, rec *httptest.ResponseRecorder, status int) map[string]any {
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

// Names 回傳列表結果的 field 值。
func Names(t *testing.T, m map[string]any, field string) []string {
	t.Helper()
	var out []string
	for _, r := range m["results"].([]any) {
		out = append(out, r.(map[string]any)[field].(string))
	}
	return out
}

// Keys 回傳 JSON 物件的 key，依出現的順序。
func Keys(t *testing.T, raw []byte) []string {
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

// MustJSON 把 v 轉成 JSON。
func MustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ID 把 id 轉成路徑中的字串。
func ID(n int64) string { return strconv.FormatInt(n, 10) }
