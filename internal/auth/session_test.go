package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

func newDB(t *testing.T) (*pgxpool.Pool, *identity.Service) {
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

func TestSessionLifecycle(t *testing.T) {
	ctx := t.Context()
	pool, users := newDB(t)
	s := NewSessions(pool, false)
	u := newUser(t, users, "alice")
	const age = 30 * time.Minute

	sess, err := s.Create(ctx, u.ID, age)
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
	id, got, err := s.lookup(ctx, sess.Token, age)
	if err != nil || id != u.ID || got.Refreshed {
		t.Fatalf("lookup = %d, %+v, %v", id, got, err)
	}

	// 剩餘時間少於逾時減 refreshMargin 時延長。
	if _, err := pool.Exec(ctx, `UPDATE sessions SET expires = now() + interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	_, got, err = s.lookup(ctx, sess.Token, age)
	if err != nil || !got.Refreshed || time.Until(got.Expires) <= age-time.Minute {
		t.Fatalf("lookup after idle = %+v, %v", got, err)
	}

	// 逾時被調短時，到期時間跟著縮短。
	_, got, err = s.lookup(ctx, sess.Token, 5*time.Minute)
	if err != nil || !got.Refreshed || time.Until(got.Expires) > 5*time.Minute {
		t.Fatalf("lookup with shorter age = %+v, %v", got, err)
	}

	// 過期的 session 無效，也不會被延長。
	if _, err := pool.Exec(ctx, `UPDATE sessions SET expires = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.lookup(ctx, sess.Token, age); !errors.Is(err, errNoSession) {
		t.Errorf("expired lookup err = %v", err)
	}
	if n, err := s.DeleteExpired(ctx); err != nil || n != 1 {
		t.Errorf("DeleteExpired = %d, %v", n, err)
	}

	// 格式不正確或不存在的 token。
	for _, token := range []string{"", "short", sess.Token[:len(sess.Token)-1] + "!", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if _, _, err := s.lookup(ctx, token, age); !errors.Is(err, errNoSession) {
			t.Errorf("lookup(%q) err = %v", token, err)
		}
		if err := s.Delete(ctx, token); err != nil {
			t.Errorf("Delete(%q) = %v", token, err)
		}
	}
}

func TestDeleteSessions(t *testing.T) {
	ctx := t.Context()
	pool, users := newDB(t)
	s := NewSessions(pool, false)
	alice, bob := newUser(t, users, "alice"), newUser(t, users, "bob")
	a1, _ := s.Create(ctx, alice.ID, time.Hour)
	a2, _ := s.Create(ctx, alice.ID, time.Hour)
	b1, err := s.Create(ctx, bob.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, a1.Token); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.lookup(ctx, a1.Token, time.Hour); !errors.Is(err, errNoSession) {
		t.Errorf("deleted session err = %v", err)
	}
	if n, err := s.DeleteUser(ctx, alice.ID); err != nil || n != 1 {
		t.Errorf("DeleteUser = %d, %v", n, err)
	}
	if _, _, err := s.lookup(ctx, a2.Token, time.Hour); !errors.Is(err, errNoSession) {
		t.Errorf("session of alice still valid: %v", err)
	}
	if _, _, err := s.lookup(ctx, b1.Token, time.Hour); err != nil {
		t.Errorf("session of bob: %v", err)
	}
}

func TestRunCleanup(t *testing.T) {
	ctx := t.Context()
	pool, users := newDB(t)
	s := NewSessions(pool, false)
	u := newUser(t, users, "alice")
	if _, err := s.Create(ctx, u.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET expires = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		s.RunCleanup(runCtx, time.Hour, slog.New(slog.DiscardHandler))
		close(done)
	}()
	// 第一輪在啟動時立即執行。
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM sessions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired session was not deleted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunCleanup did not stop after cancel")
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
