package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 來源位址去掉 port；IPv6 以 /64 計算，IPv4-mapped 視為 IPv4（ADR 0041）。
func TestLimitKey(t *testing.T) {
	same := [][2]string{
		{"192.0.2.1:1234", "192.0.2.1:5678"},
		{"[2001:db8::1]:1", "[2001:db8::ffff:1]:2"},
		{"[::ffff:192.0.2.1]:1", "192.0.2.1:2"},
		{"[fe80::1%eth0]:1", "[fe80::2]:1"},
		{"192.0.2.1", "192.0.2.1:1"},
	}
	for _, c := range same {
		if limitKey("a", c[0]) != limitKey("a", c[1]) {
			t.Errorf("%s and %s have different keys", c[0], c[1])
		}
	}
	diff := [][2]string{
		{"192.0.2.1:1", "192.0.2.2:1"},
		{"[2001:db8::1]:1", "[2001:db8:0:1::1]:1"},
	}
	for _, c := range diff {
		if limitKey("a", c[0]) == limitKey("a", c[1]) {
			t.Errorf("%s and %s have the same key", c[0], c[1])
		}
	}
	if limitKey("a", "192.0.2.1:1") == limitKey("b", "192.0.2.1:1") {
		t.Error("different usernames have the same key")
	}
	// 帳號與位址之間有分隔，不會拼成相同的字串。
	if limitKey("a1", "92.0.2.1:1") == limitKey("a", "192.0.2.1:1") {
		t.Error("username and address are not separated")
	}
}

func TestLockDuration(t *testing.T) {
	for n, want := range map[int]time.Duration{
		5: time.Minute, 6: 2 * time.Minute, 7: 4 * time.Minute, 10: 32 * time.Minute, 11: time.Hour, 100: time.Hour,
	} {
		if got := lockDuration(n); got != want {
			t.Errorf("lockDuration(%d) = %v, want %v", n, got, want)
		}
	}
	// 失敗次數一直增加時鎖定時間不會溢位成負數或變短。
	prev := time.Duration(0)
	for n := failureThreshold; n <= 1000; n++ {
		d := lockDuration(n)
		if d < prev || d > lockMax {
			t.Fatalf("lockDuration(%d) = %v after %v", n, d, prev)
		}
		prev = d
	}
	if e := Throttled(1500 * time.Millisecond); e.Status != 429 || e.RetryAfter != 2 || e.Detail != "Request was throttled. Expected available in 2 seconds." {
		t.Errorf("Throttled = %+v", e)
	}
	if e := Throttled(time.Second); e.Detail != "Request was throttled. Expected available in 1 second." {
		t.Errorf("Throttled(1s) = %q", e.Detail)
	}
}

// Done 不記錄結果；等待中的請求取消時回傳 ctx 的錯誤；所有請求結束後不留下記憶體中的狀態。
func TestAttemptDone(t *testing.T) {
	ctx := t.Context()
	pool, _ := newDB(t)
	l := NewLimiter(pool, nil)
	const addr = "192.0.2.1:1"
	rows := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM auth_failures").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a, err := l.Begin(ctx, MethodBasic, "alice", addr)
	if err != nil {
		t.Fatal(err)
	}
	a.Done()
	a.Done()
	if err := a.Fail(ctx); err != nil { // 結束後沒有作用
		t.Fatal(err)
	}
	if n := rows(); n != 0 {
		t.Errorf("rows after Done = %d", n)
	}

	for range failureThreshold - 1 {
		a, err := l.Begin(ctx, MethodBasic, "alice", addr)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Fail(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// 再一次就達到門檻：同時只能驗證一個，其他的等待。
	first, err := l.Begin(ctx, MethodBasic, "alice", addr)
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithCancel(ctx)
	errc := make(chan error, 1)
	go func() {
		_, err := l.Begin(waitCtx, MethodBasic, "alice", addr)
		errc <- err
	}()
	select {
	case err := <-errc:
		t.Fatalf("second Begin returned %v while the first is in flight", err)
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Begin = %v", err)
	}
	if err := first.Succeed(ctx); err != nil {
		t.Fatal(err)
	}
	if n := rows(); n != 0 {
		t.Errorf("rows after success = %d", n)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.inflight) != 0 {
		t.Errorf("inflight = %v", l.inflight)
	}
}
