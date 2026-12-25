package auth

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// failureLogWindow 是驗證失敗的 log 節流的期間（ADR 0041）。
const failureLogWindow = time.Minute

// FailureLog 記錄驗證失敗的 warning，在這個副本的記憶體中節流（ADR 0041、#33）：同一個（驗證方式, 帳號,
// 來源位址）在 failureLogWindow 內只記第一筆，之後再記時附上這段期間略過的次數（suppressed）。不跨副本同步。
//
// 過期的項目在之後的呼叫中順便清除，清除時有略過的次數就另外記一筆彙總。之後都沒有驗證失敗時，最後一段
// 期間略過的次數不會記錄。nil 的 FailureLog 不節流。
type FailureLog struct {
	now func() time.Time // 測試用；nil 為 time.Now

	mu        sync.Mutex
	entries   map[failureLogKey]*failureLogEntry
	lastSweep time.Time
}

type failureLogKey struct {
	method   Method
	username string
	addr     string
}

type failureLogEntry struct {
	start      time.Time // 這段期間第一筆記錄的時間
	suppressed int       // 這段期間略過的次數
}

// NewFailureLog 建立 FailureLog。
func NewFailureLog() *FailureLog {
	return &FailureLog{entries: make(map[failureLogKey]*failureLogEntry)}
}

// Record 記錄一次驗證失敗：方式、帳號（沒有時省略）與來源位址，不記密碼。logger 為 nil 時不記錄。
func (f *FailureLog) Record(ctx context.Context, logger *slog.Logger, method Method, username, remoteAddr string) {
	if logger == nil {
		return
	}
	attrs := []any{"method", string(method)}
	if username != "" {
		attrs = append(attrs, "username", username)
	}
	attrs = append(attrs, "remote_addr", remoteAddr)
	if f == nil {
		logger.WarnContext(ctx, "authentication failed", attrs...)
		return
	}
	log, suppressed, expired := f.allow(failureLogKey{method, username, remoteAddr})
	for _, e := range expired {
		logger.WarnContext(ctx, "authentication failures suppressed", e.attrs()...)
	}
	if !log {
		return
	}
	if suppressed > 0 {
		attrs = append(attrs, "suppressed", suppressed)
	}
	logger.WarnContext(ctx, "authentication failed", attrs...)
}

// expiredEntry 是清除時還有略過次數的項目。
type expiredEntry struct {
	key        failureLogKey
	suppressed int
}

func (e expiredEntry) attrs() []any {
	attrs := []any{"method", string(e.key.method)}
	if e.key.username != "" {
		attrs = append(attrs, "username", e.key.username)
	}
	return append(attrs, "remote_addr", e.key.addr, "suppressed", e.suppressed)
}

// allow 回傳這次是否要記錄、要附上的略過次數，以及順便清除的過期項目中還有略過次數的。
func (f *FailureLog) allow(key failureLogKey) (log bool, suppressed int, expired []expiredEntry) {
	now := time.Now()
	if f.now != nil {
		now = f.now()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if now.Sub(f.lastSweep) >= failureLogWindow {
		f.lastSweep = now
		for k, e := range f.entries {
			if k != key && now.Sub(e.start) >= failureLogWindow {
				if e.suppressed > 0 {
					expired = append(expired, expiredEntry{k, e.suppressed})
				}
				delete(f.entries, k)
			}
		}
	}
	e := f.entries[key]
	switch {
	case e == nil:
		f.entries[key] = &failureLogEntry{start: now}
		return true, 0, expired
	case now.Sub(e.start) >= failureLogWindow:
		suppressed = e.suppressed
		*e = failureLogEntry{start: now}
		return true, suppressed, expired
	default:
		e.suppressed++
		return false, 0, expired
	}
}
