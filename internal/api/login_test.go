package api_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
)

// 登入在驗證密碼之後、建立 session 之前，密碼被重設或使用者被刪除時，不能以舊密碼取得 session。
func TestLoginWhilePasswordChanges(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(context.Context, pgx.Tx, *identity.Service, int64) error // 在鎖住使用者的交易中執行
		code   int
	}{
		{"password reset", func(ctx context.Context, tx pgx.Tx, s *identity.Service, id int64) error {
			if err := s.SetPassword(ctx, nil, id, "New-pw-1"); err != nil {
				return err
			}
			_, err := auth.NewSessions(tx, true).DeleteUser(ctx, id)
			return err
		}, http.StatusUnauthorized},
		{"password removed", func(ctx context.Context, _ pgx.Tx, s *identity.Service, id int64) error {
			return s.SetPassword(ctx, nil, id, "")
		}, http.StatusUnauthorized},
		{"user deleted", func(ctx context.Context, _ pgx.Tx, s *identity.Service, id int64) error {
			return s.DeleteUser(ctx, nil, id)
		}, http.StatusUnauthorized},
		// 修改其他欄位不影響登入。
		{"user updated", func(ctx context.Context, _ pgx.Tx, s *identity.Service, id int64) error {
			u, err := s.LockUser(ctx, id)
			if err != nil {
				return err
			}
			u.FirstName = "M"
			_, err = s.UpdateUser(ctx, nil, u)
			return err
		}, http.StatusFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := apitest.New(t)
			ctx := t.Context()
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background()) //nolint:errcheck // commit 之後沒有作用
			if err := c.change(ctx, tx, e.IDs.WithTx(tx), e.MemberA.ID); err != nil {
				t.Fatal(err)
			}
			// 變更還沒有 commit，舊密碼通過驗證；之後停在鎖住使用者。
			done := e.Async(nil, http.MethodPost, "/api/login/", map[string]any{"username": "memberA", "password": apitest.Password})
			e.WaitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			rec := e.Await(done)
			if rec.Code != c.code {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, c.code, rec.Body)
			}
			want := 1
			if c.code == http.StatusUnauthorized {
				want = 0
				// 與密碼錯誤的回應相同。
				wrong := e.Do(nil, http.MethodPost, "/api/login/", map[string]any{"username": "memberA", "password": "wrong"})
				if rec.Body.String() != wrong.Body.String() || rec.Header().Get("WWW-Authenticate") != wrong.Header().Get("WWW-Authenticate") {
					t.Errorf("response = %v %s, want %v %s", rec.Header(), rec.Body, wrong.Header(), wrong.Body)
				}
				if v := rec.Header().Get("Set-Cookie"); v != "" {
					t.Errorf("Set-Cookie is set")
				}
			}
			var sessions, records, logins int
			if err := e.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM sessions),
				(SELECT count(*) FROM activity_stream WHERE object_type = 'session'),
				(SELECT count(*) FROM users WHERE last_login IS NOT NULL)`).Scan(&sessions, &records, &logins); err != nil {
				t.Fatal(err)
			}
			if sessions != want || records != want || logins != want {
				t.Errorf("sessions = %d, records = %d, logins = %d, want %d", sessions, records, logins, want)
			}
		})
	}
}

// 登入先鎖住使用者時，重設密碼等它結束，再刪除它剛建立的 session。
func TestPasswordResetWhileLoggingIn(t *testing.T) {
	e := apitest.New(t)
	ctx := t.Context()
	_, version, err := e.IDs.AuthenticateVersion(ctx, "memberA", apitest.Password)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // commit 之後沒有作用
	if _, err := auth.NewSessions(tx, true).Login(ctx, auth.LoginParams{
		UserID: e.MemberA.ID, PasswordVersion: version, Age: time.Hour, RemoteAddr: "192.0.2.1:1",
	}); err != nil {
		t.Fatal(err)
	}
	done := e.Async(&e.Super, http.MethodPatch, fmt.Sprintf("/api/gateway/v1/users/%d/", e.MemberA.ID), map[string]any{"password": "New-pw-1"})
	e.WaitForLockWaiters(1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if rec := e.Await(done); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	var n int
	if err := e.Pool.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE user_id = $1", e.MemberA.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("sessions = %d, want 0, %v", n, err)
	}
}

// 登入時以目前的參數重新雜湊同一個密碼，不算修改密碼。
func TestLoginRehash(t *testing.T) {
	e := apitest.New(t)
	ctx := t.Context()
	weak := password.Params{Memory: 32, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	if err := identity.New(e.Pool, password.New(weak, 0), nil).SetPassword(ctx, nil, e.MemberA.ID, apitest.Password); err != nil {
		t.Fatal(err)
	}
	hash := func() (h string) {
		t.Helper()
		if err := e.Pool.QueryRow(ctx, "SELECT password FROM users WHERE id = $1", e.MemberA.ID).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}
	before := hash()
	rec := e.Do(nil, http.MethodPost, "/api/login/", map[string]any{"username": "memberA", "password": apitest.Password})
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if hash() == before {
		t.Error("the password was not rehashed")
	}
}

// session 登入以 NFKC 正規化帳號，同 Django 的 AuthenticationForm；Basic 驗證不正規化，同 DRF（#31）。
func TestLoginNormalizesUsername(t *testing.T) {
	e := apitest.New(t)
	rec := e.Do(nil, http.MethodPost, "/api/login/", map[string]any{"username": "ｍｅｍｂｅｒＡ", "password": apitest.Password})
	if rec.Code != http.StatusFound {
		t.Errorf("login with a full-width username: status = %d, body = %s", rec.Code, rec.Body)
	}
	full := identity.User{Username: "ｍｅｍｂｅｒＡ"}
	if rec := e.Do(&full, http.MethodGet, "/api/v2/me/", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("Basic with a full-width username: status = %d", rec.Code)
	}
}
