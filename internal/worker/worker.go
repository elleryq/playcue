// Package worker 登記執行中的 worker 行程、更新心跳，並找出失聯的 worker（ADR 0042）。
package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	// DefaultInterval 是更新心跳與檢查失聯的間隔。
	DefaultInterval = 10 * time.Second
	// DefaultTimeout 是沒有更新心跳多久視為失聯。
	DefaultTimeout = time.Minute
)

// Worker 是這個行程的登記。
type Worker struct {
	Conn   store.Conn
	Logger *slog.Logger
	// Name 是節點名稱。
	Name string
	// Session 是登記期間執行的工作，id 是這次登記的 id；nil 時只更新心跳。
	//
	// ctx 在停止，或更新心跳時發現登記已被刪除（被判定失聯）時取消；Session 要等到 ctx 取消後才回傳，
	// 回傳前會持續更新心跳。之後以新的 id 再執行一次。
	//
	// 連不到資料庫時不會取消，所以被判定失聯之後 Session 可能還在執行，而舊的 id 控制中的工作已由負責者
	// 處理：寫入它們的狀態時，要在同一個交易中確認登記還在。
	Session func(ctx context.Context, id int64)
	// Interval、Timeout 為 0 時使用 DefaultInterval、DefaultTimeout。
	Interval, Timeout time.Duration
}

// Run 登記並定期更新心跳，直到 ctx 取消；回傳前等 Session 結束並刪除登記。
func (w *Worker) Run(ctx context.Context) {
	interval := cmp.Or(w.Interval, DefaultInterval)
	timeout := cmp.Or(w.Timeout, DefaultTimeout)
	for {
		if err := w.run(ctx, interval, timeout); err != nil && ctx.Err() == nil {
			w.Logger.ErrorContext(ctx, "worker registration ended, registering again", "error", err, "delay", interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

var errLost = errors.New("worker was declared lost")

func (w *Worker) run(ctx context.Context, interval, timeout time.Duration) error {
	q := db.New(w.Conn)
	regCtx, cancelReg := context.WithTimeout(ctx, interval)
	defer cancelReg()
	reg, err := q.RegisterWorker(regCtx, db.RegisterWorkerParams{Name: w.Name, TimeoutSeconds: timeout.Seconds()})
	if err != nil {
		return fmt.Errorf("register worker: %w", err)
	}
	logger := w.Logger.With("worker_id", reg.ID)
	logger.InfoContext(ctx, "registered worker")
	if reg.Duplicates > 0 {
		// 失效後立即重新啟動時也會發生，前一個行程的紀錄稍後會判定為失聯。
		logger.WarnContext(ctx, "another worker with the same node name is still registered; node names must be unique")
	}

	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if w.Session != nil {
			w.Session(sessionCtx, reg.ID)
		} else {
			<-sessionCtx.Done()
		}
	}()

	// ctx 取消之後，Session 結束之前仍要更新心跳。
	dbCtx := context.WithoutCancel(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-done:
			delCtx, cancel := context.WithTimeout(dbCtx, interval)
			defer cancel()
			if err := q.DeleteWorker(delCtx, reg.ID); err != nil {
				// 稍後會被判定為失聯。
				logger.WarnContext(ctx, "delete worker registration", "error", err)
			}
			return nil
		case <-t.C:
			beatCtx, cancelBeat := context.WithTimeout(dbCtx, interval)
			n, err := q.TouchWorker(beatCtx, reg.ID)
			cancelBeat()
			if err != nil {
				// 資料庫暫時無法使用；還沒有被判定失聯之前可以恢復。
				logger.WarnContext(ctx, "update worker heartbeat", "error", err)
			} else if n == 0 {
				cancel()
				<-done
				return errLost
			}
		}
	}
}

// Lost 是失聯的 worker。
type Lost struct {
	ID            int64
	Name          string
	Started       time.Time
	LastHeartbeat time.Time
}

// Reaper 處理失聯的 worker，由負責者執行。
type Reaper struct {
	Conn   store.Conn
	Logger *slog.Logger
	// OnLost 在刪除登記的同一個交易中處理失聯的 worker 控制中的工作；回傳錯誤時 rollback，下一輪再試。
	OnLost func(ctx context.Context, tx pgx.Tx, w Lost) error
	// Interval、Timeout 為 0 時使用 DefaultInterval、DefaultTimeout。
	Interval, Timeout time.Duration
}

// Run 定期處理失聯的 worker，直到 ctx 取消。
//
// 開始時、資料庫無法寫入之後與資料庫的時鐘跳動之後，所有的心跳可能都已過期，要先等待 Timeout 讓各
// worker 更新，才判定失聯。
func (r *Reaper) Run(ctx context.Context) {
	timeout := cmp.Or(r.Timeout, DefaultTimeout)
	g := grace{timeout: timeout}
	for {
		now, err := db.New(r.Conn).CheckWorkers(ctx)
		ok := g.ready(now, err, time.Now())
		if err != nil {
			err = fmt.Errorf("check database: %w", err)
		} else if ok {
			err = r.reapBefore(ctx, now.Add(-timeout))
		}
		if err != nil && ctx.Err() == nil {
			r.Logger.ErrorContext(ctx, "handle lost workers", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cmp.Or(r.Interval, DefaultInterval)):
		}
	}
}

// grace 決定什麼時候可以判定失聯。
type grace struct {
	timeout time.Duration
	last    time.Time // 上次確認時資料庫的時間
	until   time.Time // 本機時間，在這之前不判定
}

// ready 記錄一次確認的結果（資料庫的時間 now 或錯誤），回傳現在（本機時間 local）能不能判定失聯。
// 確認失敗，或與上次確認的時間相差超過 timeout 的一半時，重新等待 timeout。
func (g *grace) ready(now time.Time, err error, local time.Time) bool {
	if err != nil || now.Sub(g.last).Abs() > g.timeout/2 {
		g.until = local.Add(g.timeout)
	}
	if err == nil {
		g.last = now
	}
	return !local.Before(g.until)
}

// reapBefore 處理最後的心跳早於 before 的 worker，每個 worker 一個交易，其中一個失敗時繼續處理其他的。
func (r *Reaper) reapBefore(ctx context.Context, before time.Time) error {
	ids, err := db.New(r.Conn).ListLostWorkers(ctx, before)
	if err != nil {
		return fmt.Errorf("list lost workers: %w", err)
	}
	var errs []error
	for _, id := range ids {
		if err := r.reap(ctx, id, before); err != nil {
			errs = append(errs, fmt.Errorf("worker %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Reaper) reap(ctx context.Context, id int64, before time.Time) error {
	var lost Lost
	err := pgx.BeginFunc(ctx, r.Conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.LockLostWorker(ctx, db.LockLostWorkerParams{ID: id, Before: before})
		if err != nil {
			return err
		}
		lost = Lost(row)
		if r.OnLost != nil {
			if err := r.OnLost(ctx, tx, lost); err != nil {
				return err
			}
		}
		return q.DeleteWorker(ctx, id)
	})
	if lost.ID == 0 && errors.Is(err, pgx.ErrNoRows) {
		return nil // 已恢復心跳或已處理
	}
	if err != nil {
		return err
	}
	r.Logger.WarnContext(ctx, "removed lost worker", "worker_id", lost.ID, "worker_name", lost.Name, "last_heartbeat", lost.LastHeartbeat)
	return nil
}
