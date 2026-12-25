package auth

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFailureLog(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := NewFailureLog()
	f.now = func() time.Time { return now }
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey || a.Key == slog.LevelKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	record := func(method Method, username, addr string) {
		t.Helper()
		f.Record(t.Context(), logger, method, username, addr)
	}
	expect := func(step string, want ...string) {
		t.Helper()
		got := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if buf.Len() == 0 {
			got = nil
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: logs =\n%s\nwant\n%s", step, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		buf.Reset()
	}

	record(MethodBasic, "alice", "192.0.2.1:1")
	record(MethodBasic, "alice", "192.0.2.1:1")
	record(MethodBasic, "alice", "192.0.2.1:2") // 每個連線的 port 不同，仍是同一個來源
	expect("first in window", `msg="authentication failed" method=basic username=alice remote_addr=192.0.2.1:1`)

	// 方式、帳號、位址不同的各自計算；token 沒有帳號。
	record(MethodSession, "alice", "192.0.2.1:1")
	record(MethodBasic, "bob", "192.0.2.1:1")
	record(MethodBasic, "alice", "192.0.2.2:1")
	record(MethodToken, "", "192.0.2.1:1")
	record(MethodToken, "", "192.0.2.1:1")
	expect("other keys",
		`msg="authentication failed" method=session username=alice remote_addr=192.0.2.1:1`,
		`msg="authentication failed" method=basic username=bob remote_addr=192.0.2.1:1`,
		`msg="authentication failed" method=basic username=alice remote_addr=192.0.2.2:1`,
		`msg="authentication failed" method=token remote_addr=192.0.2.1:1`)

	// 期間結束後再記時附上略過的次數；其他過期而有略過次數的項目另外記一筆彙總。
	now = now.Add(failureLogWindow)
	record(MethodBasic, "alice", "192.0.2.1:1")
	expect("next window",
		`msg="authentication failures suppressed" method=token source=192.0.2.1 suppressed=1`,
		`msg="authentication failed" method=basic username=alice remote_addr=192.0.2.1:1 suppressed=2`)
	f.mu.Lock()
	if len(f.entries) != 1 {
		t.Errorf("entries after sweep = %d, want 1", len(f.entries))
	}
	f.mu.Unlock()

	now = now.Add(failureLogWindow)
	record(MethodBasic, "alice", "192.0.2.1:1")
	expect("no suppressed", `msg="authentication failed" method=basic username=alice remote_addr=192.0.2.1:1`)

	// nil 的 FailureLog 不節流；沒有 logger 時不記錄。
	var none *FailureLog
	none.Record(t.Context(), logger, MethodBasic, "alice", "192.0.2.1:1")
	none.Record(t.Context(), logger, MethodBasic, "alice", "192.0.2.1:1")
	expect("nil",
		`msg="authentication failed" method=basic username=alice remote_addr=192.0.2.1:1`,
		`msg="authentication failed" method=basic username=alice remote_addr=192.0.2.1:1`)
	f.Record(t.Context(), nil, MethodBasic, "alice", "192.0.2.1:1")

	// 過長的帳號截斷到 150 個字元；150 個字元以內的非 ASCII 帳號不截斷。
	long := strings.Repeat("a", 149) + "é" + strings.Repeat("b", 1000)
	record(MethodBasic, long, "192.0.2.9:1")
	record(MethodBasic, strings.Repeat("帳", 150), "192.0.2.9:1")
	expect("long username",
		`msg="authentication failed" method=basic username=`+strings.Repeat("a", 149)+`é… remote_addr=192.0.2.9:1`,
		`msg="authentication failed" method=basic username=`+strings.Repeat("帳", 150)+` remote_addr=192.0.2.9:1`)

	// IPv6 同一個 /64 的位址是同一個來源，彙總顯示 prefix。
	now = now.Add(failureLogWindow)
	record(MethodBasic, "v6", "[2001:db8::1]:1")
	record(MethodBasic, "v6", "[2001:db8::ffff:2]:5")
	expect("ipv6", `msg="authentication failed" method=basic username=v6 remote_addr=[2001:db8::1]:1`)
	now = now.Add(failureLogWindow)
	record(MethodBasic, "other", "192.0.2.10:1")
	expect("ipv6 summary",
		`msg="authentication failures suppressed" method=basic username=v6 source=2001:db8::/64 suppressed=1`,
		`msg="authentication failed" method=basic username=other remote_addr=192.0.2.10:1`)

	// 同一個來源的帳號超過上限時，其他帳號合併成一個項目。
	now = now.Add(failureLogWindow)
	for i := range failureLogMaxPerHost + 3 {
		f.Record(t.Context(), logger, MethodBasic, fmt.Sprint("x", i), "198.51.100.1:1")
	}
	if n := strings.Count(buf.String(), "authentication failed"); n != failureLogMaxPerHost+1 {
		t.Errorf("logged %d failures, want %d", n, failureLogMaxPerHost+1)
	}
	if !strings.Contains(buf.String(), fmt.Sprintf(`msg="authentication failed" method=basic username=x%d remote_addr=198.51.100.1:1 other_usernames=true`, failureLogMaxPerHost)) {
		t.Errorf("no merged entry:\n%s", buf.String())
	}
	buf.Reset()
	now = now.Add(failureLogWindow)
	record(MethodBasic, "other", "192.0.2.10:1")
	expect("merged summary",
		`msg="authentication failures suppressed" method=basic source=198.51.100.1 other_usernames=true suppressed=2`,
		`msg="authentication failed" method=basic username=other remote_addr=192.0.2.10:1`)

	// 項目達到上限時新的組合不記錄，下一次清除時記一筆彙總。來源不同才會用完上限。
	now = now.Add(failureLogWindow)
	for i := range failureLogMaxEntries + 3 {
		f.Record(t.Context(), logger, MethodBasic, "u0", fmt.Sprintf("10.%d.%d.%d:1", i>>16&255, i>>8&255, i&255))
	}
	if n := strings.Count(buf.String(), "authentication failed"); n != failureLogMaxEntries {
		t.Errorf("logged %d failures, want %d", n, failureLogMaxEntries)
	}
	buf.Reset()
	now = now.Add(failureLogWindow)
	record(MethodBasic, "u0", "10.0.0.0:1")
	expect("overflow",
		`msg="authentication failures suppressed" suppressed=3 reason="too many distinct sources"`,
		`msg="authentication failed" method=basic username=u0 remote_addr=10.0.0.0:1`)
	f.mu.Lock()
	if len(f.entries) != 1 || len(f.perHost) != 1 {
		t.Errorf("after sweep: %d entries, %d hosts", len(f.entries), len(f.perHost))
	}
	f.mu.Unlock()
}

// 表滿時不等這段期間結束，先清除已經過期的項目，新的組合照常記錄。
func TestFailureLogFullSweep(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := NewFailureLog()
	f.now = func() time.Time { return now }
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	f.Record(t.Context(), logger, MethodBasic, "first", "192.0.2.1:1") // 每段期間的清除從這裡開始
	now = now.Add(failureLogWindow / 2)
	for i := range failureLogMaxEntries {
		f.Record(t.Context(), logger, MethodBasic, "u", fmt.Sprintf("10.%d.%d.%d:1", i>>16&255, i>>8&255, i&255))
	}
	// 1 分鐘時每段期間的清除沒有過期的項目；表中的項目在 1.5 分鐘時過期，下一次每段期間的清除在 2 分鐘。
	now = now.Add(failureLogWindow/2 + time.Second)
	f.Record(t.Context(), logger, MethodBasic, "overflow", "192.0.2.3:1")
	now = now.Add(failureLogWindow / 2)
	buf.Reset()
	f.Record(t.Context(), logger, MethodBasic, "new", "192.0.2.2:1")
	if !strings.Contains(buf.String(), "username=new") {
		t.Errorf("new key not logged after the table expired:\n%s", buf.String())
	}
}

// 多個請求同時記錄時，每個組合在一段期間內只記一筆（以 -race 執行）。
func TestFailureLogConcurrent(t *testing.T) {
	f := NewFailureLog()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				f.Record(t.Context(), logger, MethodBasic, fmt.Sprint("u", (g+i)%4), fmt.Sprintf("192.0.2.%d:%d", i%2, g))
			}
		})
	}
	wg.Wait()
	if n := strings.Count(buf.String(), "authentication failed"); n != 8 {
		t.Errorf("logged %d lines, want 8 (4 users x 2 sources):\n%s", n, buf.String())
	}
}
