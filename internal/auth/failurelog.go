package auth

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	// failureLogWindow 是驗證失敗的 log 節流的期間（ADR 0041）。
	failureLogWindow = time.Minute
	// failureLogMaxEntries 是記憶體中節流的項目上限；超過時新的項目不記錄，只計入彙總的次數。
	failureLogMaxEntries = 10000
	// failureLogMaxPerHost 是同一個來源位址不同帳號的項目上限；超過時該來源其他帳號的失敗合併成一個項目
	// （不記帳號），避免單一來源以大量帳號用完 failureLogMaxEntries。
	failureLogMaxPerHost = 20
	// maxLoggedUsername 是 log 中帳號的長度上限（字元數，同帳號欄位的上限）；更長的帳號不可能存在，截斷
	// 避免以超長的帳號灌爆 log。
	maxLoggedUsername = 150
	// failureLogFullSweep 是表滿時提前清除的最小間隔。
	failureLogFullSweep = time.Second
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
	perHost   map[string]int // 每個來源位址的項目數
	overflow  int            // 達到上限而沒有記錄的次數
	lastSweep time.Time      // 上一次每段期間的清除
	lastFull  time.Time      // 上一次因為表滿而提前的清除
}

type failureLogEntry struct {
	method     Method
	username   string // 已截斷；otherUsers 時為空字串
	otherUsers bool   // 來源位址超過 failureLogMaxPerHost 後其他帳號的合併項目
	host       string
	start      time.Time // 這段期間第一筆記錄的時間
	suppressed int       // 這段期間略過的次數
}

// NewFailureLog 建立 FailureLog。
func NewFailureLog() *FailureLog {
	return &FailureLog{entries: make(map[[sha256.Size]byte]*failureLogEntry), perHost: make(map[string]int)}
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
	log, other, suppressed, expired, overflow := f.allow(method, username, host)
	for _, e := range expired {
		// 彙總以正規化後的來源（source）記錄，與一般的 remote_addr（含 port）分開。
		attrs := []any{"method", string(e.method)}
		if e.username != "" {
			attrs = append(attrs, "username", e.username)
		}
		attrs = append(attrs, "source", sourceLabel(e.host))
		if e.otherUsers {
			attrs = append(attrs, "other_usernames", true)
		}
		logger.WarnContext(ctx, "authentication failures suppressed", append(attrs, "suppressed", e.suppressed)...)
	}
	if overflow > 0 {
		logger.WarnContext(ctx, "authentication failures suppressed", "suppressed", overflow, "reason", "too many distinct sources")
	}
	if !log {
		return
	}
	if other {
		// 這個來源的帳號太多：只記這段期間的第一個，之後的合併計算。
		attrs = append(attrs, "other_usernames", true)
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

// truncateUsername 把帳號截斷到 maxLoggedUsername 個字元。
func truncateUsername(s string) string {
	n := 0
	for i := range s {
		if n == maxLoggedUsername {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

// sourceLabel 是彙總中顯示的來源：IPv6 加上計數的 prefix 長度（/64），不會被當成單一位址。
func sourceLabel(host string) string {
	if a, err := netip.ParseAddr(host); err == nil && a.Is6() {
		return host + "/64"
	}
	return host
}

// allow 回傳這次是否要記錄、是否為來源的合併項目、要附上的略過次數，以及順便清除的過期項目中還有略過
// 次數的、上一段期間因為達到上限而沒有記錄的次數。
func (f *FailureLog) allow(method Method, username, host string) (log, other bool, suppressed int, expired []failureLogEntry, overflow int) {
	now := time.Now()
	if f.now != nil {
		now = f.now()
	}
	key := sha256.Sum256([]byte(string(method) + "\x00" + username + "\x00" + host))
	otherKey := sha256.Sum256([]byte(string(method) + "\x00\x00" + host + "\x00other"))
	f.mu.Lock()
	defer f.mu.Unlock()
	window := now.Sub(f.lastSweep) >= failureLogWindow
	// 表滿時不等這段期間結束，先清除已經過期的項目（最多每秒一次）。
	full := len(f.entries) >= failureLogMaxEntries && now.Sub(f.lastFull) >= failureLogFullSweep
	if window || full {
		if full {
			f.lastFull = now
		}
		for k, e := range f.entries {
			if k != key && k != otherKey && now.Sub(e.start) >= failureLogWindow {
				if e.suppressed > 0 {
					expired = append(expired, *e)
				}
				f.remove(k, e)
			}
		}
		if window {
			f.lastSweep = now
			overflow, f.overflow = f.overflow, 0
		}
	}
	e := f.entries[key]
	if e == nil && f.perHost[host] >= failureLogMaxPerHost {
		key, e, other = otherKey, f.entries[otherKey], true
	}
	switch {
	case e == nil && len(f.entries) >= failureLogMaxEntries:
		f.overflow++
		return false, other, 0, expired, overflow
	case e == nil:
		// 複製字串：截斷的帳號與 host 都是請求內容的子字串，保留它們會留住整個 header。
		e = &failureLogEntry{method: method, host: strings.Clone(host), otherUsers: other, start: now}
		if !other {
			e.username = strings.Clone(username)
		}
		f.entries[key] = e
		f.perHost[e.host]++
		return true, other, 0, expired, overflow
	case now.Sub(e.start) >= failureLogWindow:
		suppressed = e.suppressed
		e.start, e.suppressed = now, 0
		return true, other, suppressed, expired, overflow
	default:
		e.suppressed++
		return false, other, 0, expired, overflow
	}
}

// remove 刪除一個項目（呼叫時持有 f.mu）。
func (f *FailureLog) remove(k [sha256.Size]byte, e *failureLogEntry) {
	delete(f.entries, k)
	if f.perHost[e.host]--; f.perHost[e.host] <= 0 {
		delete(f.perHost, e.host)
	}
}
