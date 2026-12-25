package auth

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"sync"
	"time"
)

const (
	// failureLogWindow 是驗證失敗的 log 節流的期間（ADR 0041）。
	failureLogWindow = time.Minute
	// failureLogMaxEntries 是記憶體中節流的項目上限；超過時新的項目不記錄，只計入彙總的次數。
	failureLogMaxEntries = 10000
	// maxLoggedUsername 是 log 中帳號的長度上限（byte，同 Django 帳號欄位的 150 字元以 ASCII 計）；
	// 更長的帳號不可能存在，截斷避免以超長的帳號灌爆 log。
	maxLoggedUsername = 150
)

// FailureLog 記錄驗證失敗的 warning，在這個副本的記憶體中節流（ADR 0041、#33）：同一個（驗證方式, 帳號,
// 來源位址）在 failureLogWindow 內只記第一筆，之後再記時附上這段期間略過的次數（suppressed）。來源位址
// 依計數的規則（limitHost）去掉 port、IPv6 以 /64 計算；不跨副本同步。
//
// 過期的項目在之後的呼叫中順便清除，清除時有略過的次數就另外記一筆彙總。項目達到上限時，新的組合不記錄，
// 只計入彙總的次數，在下一次清除時記錄。之後都沒有驗證失敗時，最後一段期間略過的次數不會記錄。nil 的
// FailureLog 不節流。
type FailureLog struct {
	now func() time.Time // 測試用；nil 為 time.Now

	mu        sync.Mutex
	entries   map[[sha256.Size]byte]*failureLogEntry
	overflow  int // 達到上限而沒有記錄的次數
	lastSweep time.Time
}

type failureLogEntry struct {
	method     Method
	username   string // 已截斷
	host       string
	start      time.Time // 這段期間第一筆記錄的時間
	suppressed int       // 這段期間略過的次數
}

// NewFailureLog 建立 FailureLog。
func NewFailureLog() *FailureLog {
	return &FailureLog{entries: make(map[[sha256.Size]byte]*failureLogEntry)}
}

// Record 記錄一次驗證失敗：方式、帳號（沒有時省略，過長時截斷）與來源位址，不記密碼。logger 為 nil 時
// 不記錄。
func (f *FailureLog) Record(ctx context.Context, logger *slog.Logger, method Method, username, remoteAddr string) {
	if logger == nil {
		return
	}
	username = truncateUsername(username)
	attrs := failureAttrs(method, username, remoteAddr)
	if f == nil {
		logger.WarnContext(ctx, "authentication failed", attrs...)
		return
	}
	host := limitHost(remoteAddr)
	log, suppressed, expired, overflow := f.allow(method, username, host)
	for _, e := range expired {
		logger.WarnContext(ctx, "authentication failures suppressed",
			append(failureAttrs(e.method, e.username, e.host), "suppressed", e.suppressed)...)
	}
	if overflow > 0 {
		logger.WarnContext(ctx, "authentication failures suppressed", "suppressed", overflow, "reason", "too many distinct sources")
	}
	if !log {
		return
	}
	if suppressed > 0 {
		attrs = append(attrs, "suppressed", suppressed)
	}
	logger.WarnContext(ctx, "authentication failed", attrs...)
}

func failureAttrs(method Method, username, addr string) []any {
	attrs := []any{"method", string(method)}
	if username != "" {
		attrs = append(attrs, "username", username)
	}
	return append(attrs, "remote_addr", addr)
}

// truncateUsername 把帳號截斷到 maxLoggedUsername byte（不切開 UTF-8 的字元）。
func truncateUsername(s string) string {
	if len(s) <= maxLoggedUsername {
		return s
	}
	n := 0
	for i := range s {
		if i > maxLoggedUsername {
			break
		}
		n = i
	}
	return s[:n] + "…"
}

// allow 回傳這次是否要記錄、要附上的略過次數，以及順便清除的過期項目中還有略過次數的、上一段期間因為
// 達到上限而沒有記錄的次數。
func (f *FailureLog) allow(method Method, username, host string) (log bool, suppressed int, expired []failureLogEntry, overflow int) {
	now := time.Now()
	if f.now != nil {
		now = f.now()
	}
	key := sha256.Sum256([]byte(string(method) + "\x00" + username + "\x00" + host))
	f.mu.Lock()
	defer f.mu.Unlock()
	if now.Sub(f.lastSweep) >= failureLogWindow {
		f.lastSweep = now
		for k, e := range f.entries {
			if k != key && now.Sub(e.start) >= failureLogWindow {
				if e.suppressed > 0 {
					expired = append(expired, *e)
				}
				delete(f.entries, k)
			}
		}
		overflow, f.overflow = f.overflow, 0
	}
	e := f.entries[key]
	switch {
	case e == nil && len(f.entries) >= failureLogMaxEntries:
		f.overflow++
		return false, 0, expired, overflow
	case e == nil:
		f.entries[key] = &failureLogEntry{method: method, username: username, host: host, start: now}
		return true, 0, expired, overflow
	case now.Sub(e.start) >= failureLogWindow:
		suppressed = e.suppressed
		e.start, e.suppressed = now, 0
		return true, suppressed, expired, overflow
	default:
		e.suppressed++
		return false, 0, expired, overflow
	}
}
