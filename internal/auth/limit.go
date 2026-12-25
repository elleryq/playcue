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
)

// Limiter 以（帳號, 來源位址）計算驗證失敗的次數，存在 auth_failures 表，所有副本共用（ADR 0041）。
// 只存兩者的 SHA-256，不存帳號原文（可能含有誤輸入的密碼）。
type Limiter struct {
	conn   store.Conn
	Logger *slog.Logger
}

// NewLimiter 建立 Limiter。
func NewLimiter(conn store.Conn, logger *slog.Logger) *Limiter {
	return &Limiter{conn: conn, Logger: logger}
}

// limitKey 回傳帳號與來源位址的 SHA-256。來源位址是 RemoteAddr 去掉 port；IPv6 以 /64 計算（一般分配給
// 一個用戶的範圍，避免輪換位址繞過），IPv4-mapped 的位址視為 IPv4。
func limitKey(username, remoteAddr string) []byte {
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
	h := sha256.New()
	h.Write([]byte(username))
	h.Write([]byte{0})
	h.Write([]byte(host))
	return h.Sum(nil)
}

// Attempt 是一次以帳密驗證的嘗試，由 Limiter.Begin 開始，驗證後呼叫 Fail 或 Succeed。
type Attempt struct {
	l        *Limiter
	method   Method
	addr     string
	key      []byte
	reserved bool // 已經在 Begin 中計為一次失敗
	counted  bool // 有計數，成功時要刪除
}

// Begin 在驗證密碼之前呼叫。鎖定中時回傳 Throttled 的錯誤（429，不驗證密碼）。
//
// 沒有計數時（一般的情況）只讀取一次，不寫入。已有計數時在交易中以 FOR UPDATE 鎖住它，先把這次嘗試計為
// 失敗（達到門檻時鎖定），成功時再刪除：同時送出的嘗試依序保留，鎖定之後的不會再被驗證。從零開始時同時
// 送出的第一批嘗試都會被驗證，之後才有計數（ADR 0041）。
func (l *Limiter) Begin(ctx context.Context, method Method, username, remoteAddr string) (*Attempt, error) {
	a := &Attempt{l: l, method: method, addr: remoteAddr, key: limitKey(username, remoteAddr)}
	wait, err := db.New(l.conn).AuthFailureWait(ctx, a.key)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	if wait > 0 {
		return nil, Throttled(time.Duration(wait) * time.Second)
	}
	var lock time.Duration
	err = pgx.BeginFunc(ctx, l.conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		wait, err := q.LockAuthFailureWait(ctx, a.key)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// 兩次查詢之間被刪除（例如同時成功）：照沒有計數處理。
			return nil
		case err != nil:
			return err
		case wait > 0:
			return Throttled(time.Duration(wait) * time.Second)
		}
		lock, err = record(ctx, q, a.key)
		a.reserved, a.counted = err == nil, err == nil
		return err
	})
	if err != nil {
		return nil, err
	}
	l.logLock(ctx, method, remoteAddr, lock)
	return a, nil
}

// Fail 記錄驗證失敗（Begin 已經計入時不重複計算）。
func (a *Attempt) Fail(ctx context.Context) error {
	if a.reserved {
		return nil
	}
	var lock time.Duration
	err := pgx.BeginFunc(ctx, a.l.conn, func(tx pgx.Tx) error {
		var err error
		lock, err = record(ctx, db.New(tx), a.key)
		return err
	})
	if err == nil {
		a.l.logLock(ctx, a.method, a.addr, lock)
	}
	return err
}

// Succeed 在驗證成功時刪除計數（沒有計數時不寫入）。
func (a *Attempt) Succeed(ctx context.Context) error {
	if !a.counted {
		return nil
	}
	return db.New(a.l.conn).ResetAuthFailures(ctx, a.key)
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

// logLock 在開始鎖定時記一筆 warning。不記帳號：可能含有誤輸入的密碼，失敗的紀錄（logFailure）已經有。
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
