package identity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
)

// 第一次以不存在的帳號驗證時，計算的名額已滿也能以 ctx 取消（#29）。
// 原本防時間差的雜湊在第一次使用時以 context.Background() 計算，要等名額空出來。
func TestAuthenticateFirstDummyIsCancellable(t *testing.T) {
	// 慢的參數讓佔住名額的計算持續一段時間；同時計算數為 1。
	slow := password.Params{Memory: 16 * 1024, Time: 16, Threads: 1, SaltLen: 16, KeyLen: 32}
	h := password.New(slow, 1)
	// 不查詢資料庫：含 NUL 的帳號一定不存在，直接走防時間差的路徑。
	s := identity.New(nil, h, nil)

	blocker := occupy(t, h)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := s.Authenticate(ctx, "no\x00such", "pw")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Authenticate err = %v, want DeadlineExceeded", err)
	}
	select {
	case <-blocker:
		t.Error("Authenticate returned only after the blocking hash finished")
	default:
	}
	<-blocker
}

// 存下的雜湊格式錯誤時，也以防時間差的雜湊做一次計算（#85）：名額被佔住時要等到 ctx 逾時，
// 不會立即回傳 ErrInvalidCredentials。
func TestAuthenticateMalformedHashSpendsTime(t *testing.T) {
	pool := newDB(t)
	ctx := t.Context()
	slow := password.Params{Memory: 32 * 1024, Time: 16, Threads: 1, SaltLen: 16, KeyLen: 32}
	h := password.New(slow, 1)
	s := identity.New(pool, h, nil)
	if _, err := identity.New(pool, password.New(fast, 0), nil).CreateUser(ctx, nil, identity.User{Username: "broken"}, "pw"); err != nil {
		t.Fatal(err)
	}
	queryString(t, pool, "UPDATE users SET password = 'garbage' WHERE username = 'broken' RETURNING username")

	blocker := occupy(t, h)
	actx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := s.Authenticate(actx, "broken", "pw"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Authenticate err = %v, want DeadlineExceeded", err)
	}
	<-blocker
	// 名額空出來之後回傳 ErrInvalidCredentials。
	if _, err := s.Authenticate(ctx, "broken", "pw"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("Authenticate err = %v, want ErrInvalidCredentials", err)
	}
}

// occupy 以一次計算佔住 h 的名額（h 的同時計算數要是 1），等到確實佔住後回傳；
// 計算結束時關閉回傳的 channel。
func occupy(t *testing.T, h *password.Hasher) <-chan struct{} {
	t.Helper()
	blocker := make(chan struct{})
	go func() {
		defer close(blocker)
		_, _ = h.Hash(t.Context(), "x")
	}()
	// 短逾時的計算因為等不到名額而失敗時，名額已被佔住。
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		_, err := h.Hash(ctx, "probe")
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return blocker
		}
		select {
		case <-blocker:
			t.Fatal("blocking hash finished before the probe saw it")
		default:
		}
	}
}
