package jobcontrol

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elleryq/playcue/internal/bus"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	// DefaultInterval 是沒有收到通知時重新檢查的間隔。
	DefaultInterval = 10 * time.Second
	// dbTimeout 是每次存取資料庫的時間上限，連線沒有回應時不會一直卡住。
	dbTimeout = 10 * time.Second
)

// timeouts 是各階段的時間上限，測試時縮短。
type timeouts struct {
	// cancel 是使用者取消之後等待工作在執行端結束的時間，逾時就不再等，以 canceled 結束。
	cancel time.Duration
	// stop 是 worker 停止時等待工作結束的時間。之後依序是寫完事件（1.5 倍）、寫入結果（2 倍）與釋放（3 倍）的期限，
	// 都從停止時起算。
	stop time.Duration
	// release 是釋放執行端資源的時間，逾時由 Sweeper 接手。
	release time.Duration
	// retry 是寫入結果失敗時重試的間隔。
	retry time.Duration
	// unreachable 是執行節點連續無法連線多久之後放棄執行中的工作，每隔 check 檢查一次。
	unreachable, check time.Duration
}

var defaultTimeouts = timeouts{
	cancel: 2 * time.Minute, stop: 10 * time.Second, release: 5 * time.Minute, retry: 5 * time.Second,
	unreachable: 5 * time.Minute, check: 10 * time.Second,
}

// Controller 執行指派給這個 worker 的工作。
type Controller struct {
	Conn   store.Conn
	Logger *slog.Logger
	// Executor 回傳送到執行節點 node 的執行器。
	Executor func(node string) (executor.Executor, error)
	// Reachable 回傳目前連得到的執行節點，只有這些節點的工作會指派給這個 worker。
	Reachable func() []string
	Handlers  map[job.Type]Handler
	// Wake 訂閱 job.ChannelWorker。
	Wake *bus.Subscription
	// Interval 為 0 時使用 DefaultInterval。
	Interval time.Duration

	timeouts *timeouts // nil 時是 defaultTimeouts
}

// Session 控制指派給 workerID 的工作，直到 ctx 取消，用於 worker.Worker.Session。ctx 取消（停止，或被判定失聯）
// 時中止執行中的工作，等它們結束才回傳。
func (c *Controller) Session(ctx context.Context, workerID int64) {
	s := &session{
		Controller: c, workerID: workerID, limits: *cmp.Or(c.timeouts, &defaultTimeouts),
		ended: ctx.Done(), running: map[int64]context.CancelCauseFunc{},
	}
	defer context.AfterFunc(ctx, func() { s.endedAt.Store(new(time.Now())) })()
	accepted := []string{}
	for ctx.Err() == nil {
		// 設定失敗時，下一輪再試。
		if nodes := c.Reachable(); !slices.Equal(nodes, accepted) {
			if err := s.accept(ctx, nodes); err != nil {
				c.logError(ctx, "accept jobs", err)
			} else {
				c.Logger.InfoContext(ctx, "reachable execution nodes changed", "execution_nodes", nodes)
				accepted = nodes
			}
		}
		if err := s.poll(ctx); err != nil {
			c.logError(ctx, "check assigned jobs", err)
		}
		interval := cmp.Or(c.Interval, DefaultInterval)
		if len(accepted) == 0 {
			interval = min(interval, time.Second) // 剛啟動，還沒連上 mesh
		}
		s.wait(ctx, interval)
	}
	// 先不再接受工作，再退回還沒開始的，最後等執行中的工作結束。失敗時由排程處理（job.Lost）。
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbTimeout)
	defer cancel()
	if err := errors.Join(s.accept(stopCtx, []string{}), job.Return(stopCtx, c.Conn, workerID)); err != nil {
		c.logError(stopCtx, "stop accepting jobs", err)
	}
	s.wg.Wait()
}

func (c *Controller) logError(ctx context.Context, msg string, err error) {
	if ctx.Err() == nil {
		c.Logger.ErrorContext(ctx, msg, "error", err)
	}
}

// session 是一次登記期間的狀態。
type session struct {
	*Controller
	workerID int64
	limits   timeouts
	ended    <-chan struct{} // 登記期間結束（停止或被判定失聯）時關閉；個別的工作可能更早取消
	endedAt  atomic.Pointer[time.Time]
	wg       sync.WaitGroup

	mu      sync.Mutex
	running map[int64]context.CancelCauseFunc // 執行中的工作
}

// accept 登記可以指派給這個 worker 的執行節點。
func (s *session) accept(ctx context.Context, nodes []string) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return db.New(s.Conn).SetWorkerExecutionNodes(ctx, db.SetWorkerExecutionNodesParams{ID: s.workerID, ExecutionNodes: nodes})
}

// wait 等到有給這個 worker 的通知，或經過 interval。
func (s *session) wait(ctx context.Context, interval time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, interval)
	defer cancel()
	id := strconv.FormatInt(s.workerID, 10)
	for {
		m, err := s.Wake.Next(ctx)
		if err != nil || m.Resync || m.Payload == id {
			return
		}
	}
}

var errCanceled = errors.New("job was canceled")

// poll 開始執行新指派的工作，並取消使用者要求取消的。
func (s *session) poll(ctx context.Context) error {
	dbCtx, cancelDB := context.WithTimeout(ctx, dbTimeout)
	defer cancelDB()
	rows, err := db.New(s.Conn).ListWorkerJobs(dbCtx, s.workerID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		s.mu.Lock()
		cancel, ok := s.running[row.ID]
		s.mu.Unlock()
		switch {
		case ok && row.CancelFlag:
			cancel(errCanceled)
		case !ok && job.Status(row.Status) == job.Waiting:
			s.start(ctx, row.ID)
		case !ok:
			// Claim 的 commit 成功但沒有收到回應，沒有送出。剛結束的工作也會到這裡，此時 Finish 回傳 ErrState。
			o := job.Outcome{Status: job.Error, Explanation: explainInternal}
			if row.CancelFlag {
				o = job.Outcome{Status: job.Canceled}
			}
			err := job.Finish(dbCtx, s.Conn, row.ID, s.workerID, o, nil)
			if err == nil {
				err = db.New(s.Conn).AbandonWorkUnit(dbCtx, row.WorkUnitID)
			}
			if err != nil && !errors.Is(err, job.ErrState) {
				return err
			}
		}
	}
	return nil
}

func (s *session) start(ctx context.Context, id int64) {
	ctx, cancel := context.WithCancelCause(ctx)
	s.mu.Lock()
	s.running[id] = cancel
	s.mu.Unlock()
	s.wg.Go(func() {
		defer cancel(nil)
		r := &run{session: s, id: id, unitID: executor.NewID(id), logger: s.Logger.With("job_id", id)}
		r.do(ctx, func() {
			s.mu.Lock()
			delete(s.running, id)
			s.mu.Unlock()
		})
	})
}

// afterEnd 在登記期間結束、再經過 d 之後呼叫 f，d 從結束時起算。回傳的函式取消等待。
func (s *session) afterEnd(d time.Duration, f func()) (cancel func()) {
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
			return
		case <-s.ended:
		}
		if at := s.endedAt.Load(); at != nil { // 剛結束時可能還沒有記下
			d -= time.Since(*at)
		}
		select {
		case <-done:
		case <-time.After(d):
			f()
		}
	}()
	return func() { close(done) }
}
