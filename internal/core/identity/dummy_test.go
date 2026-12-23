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

	blocker := make(chan struct{})
	go func() {
		defer close(blocker)
		_, _ = h.Hash(context.Background(), "x")
	}()
	// 等到名額被佔住：此時短逾時的計算會因為等不到名額而失敗。
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		_, err := h.Hash(ctx, "probe")
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			break
		}
		select {
		case <-blocker:
			t.Fatal("blocking hash finished before the probe saw it")
		default:
		}
	}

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
