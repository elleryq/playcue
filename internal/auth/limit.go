package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// 驗證失敗的限制（ADR 0041）。
const (
	// failureThreshold 次失敗（failureWindow 內）時開始鎖定。
	failureThreshold = 5
	// failureWindow 是重新計算的時間：最後一次失敗或鎖定結束超過這段時間後從 1 開始。
	failureWindow = 15 * time.Minute
	// lockBase 是第一次鎖定的時間，之後每次失敗加倍，最多 lockMax。
	lockBase = time.Minute
	lockMax  = time.Hour
	// authFailureCleanupLockID 是清理過期計數時取得的 advisory lock。
	authFailureCleanupLockID int64 = 0x706c61796166 // "playaf"
	// recordTimeout 是記錄一次失敗的時間上限（不隨請求取消）。
	recordTimeout = 10 * time.Second
)

// Limiter 以（帳號, 來源位址）計算驗證失敗的次數，存在 auth_failures 表，所有副本共用（ADR 0041）。
// 只存兩者的 SHA-256，不存帳號原文（可能含有誤輸入的密碼）。
type Limiter struct {
	conn   store.Conn
	Logger *slog.Logger

	mu       sync.Mutex
	inflight map[[sha256.Size]byte]*inflight
}

// inflight 是這個副本中同一個 key 正在驗證的嘗試。
type inflight struct {
	n       int           // 正在驗證的數量
	users   int           // 正在驗證、等待或讀取計數的請求數，為 0 時刪除
	version uint64        // 每次有嘗試結束時加一
	changed chan struct{} // 有嘗試結束時關閉並換新
}

// NewLimiter 建立 Limiter。
func NewLimiter(conn store.Conn, logger *slog.Logger) *Limiter {
	return &Limiter{conn: conn, Logger: logger, inflight: make(map[[sha256.Size]byte]*inflight)}
}

// limitKey 回傳帳號與來源位址（limitHost）的 SHA-256。
func limitKey(username, remoteAddr string) [sha256.Size]byte {
	return sha256.Sum256([]byte(username + "\x00" + limitHost(remoteAddr)))
}

// limitHost 回傳計數用的來源位址：RemoteAddr 去掉 port；IPv6 以 /64 計算（一般分配給一個用戶的範圍，避免
// 輪換位址繞過），IPv4-mapped 的位址視為 IPv4。
func limitHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	if a, err := netip.ParseAddr(host); err == nil {
		a = a.Unmap().WithZone("")
		if a.Is6() {
			a = netip.PrefixFrom(a, 64).Masked().Addr()
		}
		host = a.String()
	}
	return host
}

// Attempt 是一次以帳密驗證的嘗試，由 Limiter.Begin 開始，驗證後一定要呼叫 Fail、Succeed 或 Done（可以都以
// defer 呼叫 Done，結束後再呼叫沒有作用）。方法都接受 nil（沒有限制）。
type Attempt struct {
	l       *Limiter
	method  Method
	addr    string
	key     [sha256.Size]byte
	count   bool   // 開始時已有計數，成功時要刪除
	version uint64 // 開始時的 inflight.version
	done    bool
}

// Begin 在驗證密碼之前呼叫。鎖定中時回傳 Throttled 的錯誤（429，不驗證密碼）。
//
// 沒有計數時（一般的情況）只讀取一次，不寫入。這個副本中同一個 key 同時驗證的數量不超過門檻減去已失敗的
// 次數，其他的等到有嘗試結束、重新讀取計數後再決定（不拒絕，正確密碼的並行請求只是依序驗證）：同時送出
// 大量的嘗試時，每個副本最多驗證到達到門檻為止，之後的都會看到鎖定（ADR 0041）。
func (l *Limiter) Begin(ctx context.Context, method Method, username, remoteAddr string) (*Attempt, error) {
	a := &Attempt{l: l, method: method, addr: remoteAddr, key: limitKey(username, remoteAddr)}
	l.mu.Lock()
	e := l.inflight[a.key]
	if e == nil {
		e = &inflight{changed: make(chan struct{})}
		l.inflight[a.key] = e
	}
	e.users++
	l.mu.Unlock()
	for {
		l.mu.Lock()
		version := e.version
		l.mu.Unlock()
		failures, wait, err := l.state(ctx, a.key)
		if err == nil && wait > 0 {
			err = Throttled(time.Duration(wait) * time.Second)
		}
		if err != nil {
			l.mu.Lock()
			l.leave(a.key, e)
			l.mu.Unlock()
			return nil, err
		}
		l.mu.Lock()
		// 讀取期間有嘗試結束時，讀到的次數可能還沒有包含它：重新讀取。
		// 鎖定結束後次數已經超過門檻，仍然一次驗證一個。
		if e.version == version && e.n < max(1, failureThreshold-failures) {
			e.n++
			l.mu.Unlock()
			a.count, a.version = failures > 0, version
			return a, nil
		}
		changed, retry := e.changed, e.version != version
		l.mu.Unlock()
		if retry {
			continue
		}
		select {
		case <-changed:
		case <-ctx.Done():
			l.mu.Lock()
			l.leave(a.key, e)
			l.mu.Unlock()
			return nil, ctx.Err()
		}
	}
}

// state 回傳 key 目前的失敗次數與還要鎖定的秒數（沒有計數時都是 0）。
func (l *Limiter) state(ctx context.Context, key [sha256.Size]byte) (failures int, wait int64, err error) {
	r, err := db.New(l.conn).AuthFailureState(ctx, db.AuthFailureStateParams{KeyHash: key[:], WindowSeconds: int64(failureWindow / time.Second)})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	return int(r.Failures), r.Wait, err
}

// leave 結束一個請求的等待（呼叫時持有 l.mu）。
func (l *Limiter) leave(key [sha256.Size]byte, e *inflight) {
	if e.users--; e.users == 0 {
		delete(l.inflight, key)
	}
}

// Done 結束這次嘗試而不記錄結果（驗證以其他錯誤結束時）。重複呼叫沒有作用。
func (a *Attempt) Done() {
	if a == nil || a.done {
		return
	}
	a.done = true
	l := a.l
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.inflight[a.key]
	e.n--
	e.version++
	close(e.changed)
	e.changed = make(chan struct{})
	l.leave(a.key, e)
}

// Fail 記錄驗證失敗並結束這次嘗試。請求取消也照樣記錄。
func (a *Attempt) Fail(ctx context.Context) error {
	if a == nil || a.done {
		return nil
	}
	defer a.Done()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	var lock time.Duration
	err := pgx.BeginFunc(ctx, a.l.conn, func(tx pgx.Tx) error {
		var err error
		lock, err = record(ctx, db.New(tx), a.key[:])
		return err
	})
	if err == nil {
		a.l.logLock(ctx, a.method, a.addr, lock)
	}
	return err
}

// Succeed 在驗證成功時刪除計數並結束這次嘗試。開始時沒有計數、期間這個副本也沒有其他嘗試結束時不寫入。
func (a *Attempt) Succeed(ctx context.Context) error {
	if a == nil || a.done {
		return nil
	}
	defer a.Done()
	a.l.mu.Lock()
	ended := a.l.inflight[a.key].version != a.version
	a.l.mu.Unlock()
	if !a.count && !ended {
		return nil
	}
	return db.New(a.l.conn).ResetAuthFailures(ctx, a.key[:])
}

// record 計入一次失敗，達到門檻時鎖定，回傳鎖定的時間（0 表示沒有鎖定）。
func record(ctx context.Context, q *db.Queries, key []byte) (time.Duration, error) {
	n, err := q.RecordAuthFailure(ctx, db.RecordAuthFailureParams{KeyHash: key, WindowSeconds: int64(failureWindow / time.Second)})
	if err != nil || n < failureThreshold {
		return 0, err
	}
	lock := lockDuration(int(n))
	return lock, q.LockAuthFailures(ctx, db.LockAuthFailuresParams{KeyHash: key, Seconds: int64(lock / time.Second)})
}

// logLock 在開始鎖定時記一筆 warning。不記帳號：可能含有誤輸入的密碼，失敗的紀錄（FailureLog.Record）已經有。
func (l *Limiter) logLock(ctx context.Context, method Method, remoteAddr string, lock time.Duration) {
	if lock > 0 && l.Logger != nil {
		l.Logger.WarnContext(ctx, "authentication locked after repeated failures",
			"method", string(method), "remote_addr", remoteAddr, "lock_seconds", int64(lock/time.Second))
	}
}

// lockDuration 是第 n 次失敗（n >= failureThreshold）時鎖定的時間。
func lockDuration(n int) time.Duration {
	d := lockBase
	// 逐次加倍並在超過上限時停止，失敗次數再多也不會溢位。
	for i := failureThreshold; i < n && d < lockMax; i++ {
		d *= 2
	}
	return min(lockMax, d)
}

// DeleteExpired 分批刪除最後一次失敗與鎖定都已超過 failureWindow 的計數，回傳刪除的數量。
func (l *Limiter) DeleteExpired(ctx context.Context) (int64, error) {
	return deleteExpired(ctx, l.conn, authFailureCleanupLockID, func(q *db.Queries, batch int32) (int64, error) {
		return q.DeleteExpiredAuthFailures(ctx, db.DeleteExpiredAuthFailuresParams{WindowSeconds: int64(failureWindow / time.Second), Batch: batch})
	})
}

// RunCleanup 每隔 interval 刪除過期的計數，直到 ctx 取消（由 worker 角色執行）。
func (l *Limiter) RunCleanup(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	runCleanup(ctx, interval, logger, "authentication failures", l.DeleteExpired)
}

// Throttled 是鎖定中的錯誤（429），訊息與 Retry-After 同 DRF 的 Throttled。
func Throttled(wait time.Duration) *Error {
	s := int64(math.Ceil(wait.Seconds()))
	unit := "seconds"
	if s == 1 {
		unit = "second"
	}
	return &Error{Status: http.StatusTooManyRequests, Detail: fmt.Sprintf("Request was throttled. Expected available in %d %s.", s, unit), RetryAfter: s}
}
