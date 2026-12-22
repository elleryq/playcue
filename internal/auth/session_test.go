package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

func newDB(t *testing.T) (*pgxpool.Pool, *identity.Service) {
	t.Helper()
	pool := migrated.NewPool(t)
	fast := password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	return pool, identity.New(pool, password.New(fast, 0), nil)
}

func newUser(t *testing.T, users *identity.Service, name string) identity.User {
	t.Helper()
	u, err := users.CreateUser(t.Context(), nil, identity.User{Username: name}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// get 依 SessionAuth 的順序查詢並延長 session。
func (s *Sessions) get(ctx context.Context, token string, age time.Duration) (int64, *Session, error) {
	id, sess, err := s.lookup(ctx, token, age)
	if err == nil {
		err = s.refresh(ctx, sess)
	}
	return id, sess, err
}

func TestSessionLifecycle(t *testing.T) {
	ctx := t.Context()
	pool, users := newDB(t)
	s := NewSessions(pool, false)
	u := newUser(t, users, "alice")
	const age = 30 * time.Minute

	sess, err := s.Login(ctx, LoginParams{UserID: u.ID, Age: age, RemoteAddr: "192.0.2.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if !validToken(sess.Token) || time.Until(sess.Expires) <= age-time.Minute {
		t.Fatalf("session = %+v", sess)
	}
	// 資料庫只存 token 的雜湊。
	var stored []byte
	if err := pool.QueryRow(ctx, `SELECT key_hash FROM sessions`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if string(stored) == sess.Token || len(stored) != 32 {
		t.Errorf("stored key = %q", stored)
	}

	// 剛建立的 session 不需要延長。
	id, got, err := s.get(ctx, sess.Token, age)
	if err != nil || id != u.ID || got.Refreshed {
		t.Fatalf("lookup = %d, %+v, %v", id, got, err)
	}

	// 剩餘時間少於逾時減 refreshMargin 時延長；lookup 本身不寫入。
	if _, err := pool.Exec(ctx, `UPDATE sessions SET expires = now() + interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	_, got, err = s.lookup(ctx, sess.Token, age)
	if err != nil || !got.stale || got.Refreshed || time.Until(got.Expires) > 10*time.Minute {
		t.Fatalf("lookup of idle session = %+v, %v", got, err)
	}
	// 剩餘時間由資料庫計算（#43）。
	if got.Remaining > 10*time.Minute || got.Remaining < 10*time.Minute-10*time.Second {
		t.Errorf("Remaining = %v, want about 10m", got.Remaining)
	}
	_, got, err = s.get(ctx, sess.Token, age)
	if err != nil || !got.Refreshed || time.Until(got.Expires) <= age-time.Minute {
		t.Fatalf("lookup after idle = %+v, %v", got, err)
	}

	// 逾時被調短時，到期時間跟著縮短。
	_, got, err = s.get(ctx, sess.Token, 5*time.Minute)
	if err != nil || !got.Refreshed || time.Until(got.Expires) > 5*time.Minute || got.Remaining != 5*time.Minute {
		t.Fatalf("lookup with shorter age = %+v, %v", got, err)
	}

	// 只縮短的 refresh（NoRefresh）不會延長，即使 lookup 之後到期時間已經變短（其他節點先縮短）。
	_, got, err = s.lookup(ctx, sess.Token, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET expires = now() + interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	got.stale, got.shortenOnly = true, true
	if err := s.refresh(ctx, got); err != nil || got.Remaining > time.Minute || got.Remaining < 50*time.Second {
		t.Fatalf("shorten-only refresh = %+v (remaining %v), %v", got, got.Remaining, err)
	}

	// 過期的 session 無效，也不會被延長。
	if _, err := pool.Exec(ctx, `UPDATE sessions SET expires = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.get(ctx, sess.Token, age); !errors.Is(err, errNoSession) {
		t.Errorf("expired lookup err = %v", err)
	}
	if n, err := s.DeleteExpired(ctx); err != nil || n != 1 {
		t.Errorf("DeleteExpired = %d, %v", n, err)
	}

	// 格式不正確或不存在的 token。
	for _, token := range []string{"", "short", sess.Token[:len(sess.Token)-1] + "!", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if _, _, err := s.get(ctx, token, age); !errors.Is(err, errNoSession) {
			t.Errorf("lookup(%q) err = %v", token, err)
		}
		if err := s.Logout(ctx, token); err != nil {
			t.Errorf("Delete(%q) = %v", token, err)
		}
	}
}

func TestSecondsToDuration(t *testing.T) {
	if got := secondsToDuration(1e12); got != time.Duration(maxAgeSeconds)*time.Second {
		t.Errorf("secondsToDuration(1e12) = %v", got)
	}
	if got := secondsToDuration(1.5); got != 1500*time.Millisecond {
		t.Errorf("secondsToDuration(1.5) = %v", got)
	}
}

func TestDeleteSessions(t *testing.T) {
	ctx := t.Context()
	pool, users := newDB(t)
	s := NewSessions(pool, false)
	alice, bob := newUser(t, users, "alice"), newUser(t, users, "bob")
	a1, _ := s.Login(ctx, LoginParams{UserID: alice.ID, Age: time.Hour, RemoteAddr: "192.0.2.1:1"})
	a2, _ := s.Login(ctx, LoginParams{UserID: alice.ID, Age: time.Hour, RemoteAddr: "192.0.2.1:1"})
	b1, err := s.Login(ctx, LoginParams{UserID: bob.ID, Age: time.Hour, RemoteAddr: "192.0.2.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Logout(ctx, a1.Token); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.get(ctx, a1.Token, time.Hour); !errors.Is(err, errNoSession) {
		t.Errorf("deleted session err = %v", err)
	}
	if n, err := s.DeleteUser(ctx, alice.ID); err != nil || n != 1 {
		t.Errorf("DeleteUser = %d, %v", n, err)
	}
	if _, _, err := s.get(ctx, a2.Token, time.Hour); !errors.Is(err, errNoSession) {
		t.Errorf("session of alice still valid: %v", err)
	}
	if _, _, err := s.get(ctx, b1.Token, time.Hour); err != nil {
		t.Errorf("session of bob: %v", err)
	}
}

// 刪除本身由 TestSessionLifecycle 的 DeleteExpired 測試；這裡只確認取消後會結束。
func TestRunCleanupStops(t *testing.T) {
	pool, _ := newDB(t)
	s := NewSessions(pool, false)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		s.RunCleanup(ctx, time.Hour, slog.New(slog.DiscardHandler))
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunCleanup did not stop after cancel")
	}
}

func TestAgeFromSeconds(t *testing.T) {
	if got := ageFromSeconds(1800); got != 30*time.Minute {
		t.Errorf("ageFromSeconds(1800) = %v", got)
	}
	// SESSION_COOKIE_AGE 的上限（3e10 秒）超過 time.Duration 的範圍，不可溢位成負數。
	for _, secs := range []int64{maxAgeSeconds, maxAgeSeconds + 1, 30_000_000_000} {
		if got := ageFromSeconds(secs); got <= 0 || got != time.Duration(maxAgeSeconds)*time.Second {
			t.Errorf("ageFromSeconds(%d) = %v", secs, got)
		}
	}
}

// 最大的閒置逾時也能建立、使用 session。
func TestMaxAgeSession(t *testing.T) {
	ctx := t.Context()
	pool, users := newDB(t)
	s := NewSessions(pool, false)
	u := newUser(t, users, "alice")
	age := ageFromSeconds(30_000_000_000)
	sess, err := s.Login(ctx, LoginParams{UserID: u.ID, Age: age, RemoteAddr: "192.0.2.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(sess.Expires) < 200*365*24*time.Hour {
		t.Errorf("Expires = %v", sess.Expires)
	}
	if c := s.Cookie(sess); c.MaxAge <= 0 {
		t.Errorf("cookie MaxAge = %d", c.MaxAge)
	}
	if _, got, err := s.get(ctx, sess.Token, age); err != nil || got.Refreshed {
		t.Errorf("get = %+v, %v", got, err)
	}
}

func TestSessionRedactsToken(t *testing.T) {
	sess := &Session{Token: "secret-token", Age: time.Minute}
	var buf strings.Builder
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "session", sess, "identity", &Identity{Session: sess})
	for _, out := range []string{fmt.Sprint(sess), fmt.Sprintf("%+v", sess), fmt.Sprintf("%#v", sess), fmt.Sprintf("%+v", Identity{Session: sess}), buf.String()} {
		if strings.Contains(out, "secret-token") {
			t.Errorf("token in output: %s", out)
		}
	}
}

func TestCookies(t *testing.T) {
	s := NewSessions(nil, true)
	c := s.Cookie(&Session{Token: "t", Age: 30 * time.Minute})
	if c.Name != CookieName || c.Value != "t" || c.MaxAge != 1800 || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Errorf("Cookie = %+v", c)
	}
	if c := s.ClearCookie(); c.MaxAge >= 0 || c.Value != "" || c.Name != CookieName {
		t.Errorf("ClearCookie = %+v", c)
	}
	if c := NewSessions(nil, false).Cookie(&Session{Token: "t"}); c.Secure {
		t.Error("Secure set when disabled")
	}
}

// fakeAuth 是固定回傳結果的驗證器。
type fakeAuth struct {
	id    *Identity
	err   error
	calls *int
}

func (f fakeAuth) Authenticate(*http.Request) (*Identity, error) {
	*f.calls++
	return f.id, f.err
}

func TestChain(t *testing.T) {
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	alice := &Identity{User: identity.User{Username: "alice"}}
	tests := []struct {
		name   string
		chain  []fakeAuth
		want   *Identity
		err    error
		called []int // 各驗證器被呼叫的次數
	}{
		{"none", []fakeAuth{{}, {}}, nil, nil, []int{1, 1}},
		{"second", []fakeAuth{{}, {id: alice}}, alice, nil, []int{1, 1}},
		{"first stops", []fakeAuth{{id: alice}, {}}, alice, nil, []int{1, 0}},
		{"error stops", []fakeAuth{{err: ErrInvalidCredentials}, {id: alice}}, nil, ErrInvalidCredentials, []int{1, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := make([]int, len(tt.chain))
			var c Chain
			for i, f := range tt.chain {
				f.calls = &calls[i]
				c = append(c, f)
			}
			id, err := c.Authenticate(r)
			if id != tt.want || !errors.Is(err, tt.err) {
				t.Errorf("Authenticate = %v, %v", id, err)
			}
			for i := range calls {
				if calls[i] != tt.called[i] {
					t.Errorf("authenticator %d called %d times, want %d", i, calls[i], tt.called[i])
				}
			}
		})
	}
}

func TestResult(t *testing.T) {
	other := errors.New("db down")
	if st, err := Result(nil, other); !errors.Is(err, other) || st != (State{}) {
		t.Errorf("Result(other) = %+v, %v", st, err)
	}
	if st, err := Result(nil, ErrCSRF); err != nil || st.Err != ErrCSRF {
		t.Errorf("Result(ErrCSRF) = %+v, %v", st, err)
	}
	if st := FromContext(t.Context()); st.Identity != nil || st.Err != nil {
		t.Errorf("FromContext without state = %+v", st)
	}
}
