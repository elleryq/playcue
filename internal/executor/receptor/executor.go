package receptor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ansible/receptor/pkg/workceptor"

	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
)

// cleanupTimeout 是 Submit 失敗時等待清除 unit 的時間。
const cleanupTimeout = 30 * time.Second

// DefaultSubmitTimeout 是 Submit 等待執行節點收下工作的預設時間。
const DefaultSubmitTimeout = 5 * time.Minute

// pollInterval 是輪詢 unit 狀態的間隔。
const pollInterval = 200 * time.Millisecond

// Target 是工作送往的執行節點。
type Target struct {
	// Node 是執行節點的 node ID。送出工作時以 mTLS 連到它的 control
	// service，並檢查它的憑證含有這個 node ID。
	Node string
	// WorkType 是執行節點上執行 `ansible-runner worker` 的 work type，
	// 必須要求簽章（receptor 設定的 verifysignature: true）。
	WorkType string
	// SubmitTimeout 是 Submit 等待執行節點收下工作的時間上限（ctx 的期限
	// 較早時以 ctx 為準）；零值表示 DefaultSubmitTimeout。
	SubmitTimeout time.Duration
}

// Executor 把工作送到 mesh 上的一個執行節點。
type Executor struct {
	n *Node
	t Target
}

var _ executor.Executor = (*Executor)(nil)

// Executor 回傳把工作送到 t 的執行器。
func (n *Node) Executor(t Target) (*Executor, error) {
	if err := n.stopErr(); err != nil {
		return nil, err
	}
	if t.Node == "" || t.WorkType == "" {
		return nil, errors.New("receptor: target node and work type are required")
	}
	if t.SubmitTimeout < 0 {
		return nil, errors.New("receptor: submit timeout must not be negative")
	}
	t.SubmitTimeout = cmp.Or(t.SubmitTimeout, DefaultSubmitTimeout)
	return &Executor{n: n, t: t}, nil
}

// Submit 在本機配置 id 的 remote unit（執行節點上的 unit ID 也是 id）、寫入 runner.Transmit 的內容並啟動，等到
// 執行節點收下完整的工作才回傳。
//
// 第一次就連上執行節點時，執行節點拒絕工作（例如簽章不符）會直接回傳
// 錯誤。第一次連不上時，receptor 改在背景重試，之後執行節點的拒絕只會記在
// log，Submit 要等到 Target.SubmitTimeout 才失敗。Submit 也在 ctx 結束或
// 節點停止時失敗。失敗時 release unit，刪除本機的 stdin。
func (e *Executor) Submit(ctx context.Context, id string, job runner.Job) (executor.Work, error) {
	if err := e.n.stopErr(); err != nil {
		return nil, err
	}
	if !validID(id) {
		return nil, fmt.Errorf("receptor: invalid unit id %q", id)
	}
	ctx, cancel := context.WithTimeoutCause(ctx, e.t.SubmitTimeout,
		fmt.Errorf("%s did not accept the work within %s: %w", e.t.Node, e.t.SubmitTimeout, context.DeadlineExceeded))
	defer cancel()
	// 節點停止時不必等到逾時。
	ctx, cancelNode := context.WithCancelCause(ctx)
	defer cancelNode(nil)
	stop := context.AfterFunc(e.n.ctx, func() { cancelNode(e.n.stopErr()) })
	defer stop()
	// 一定使用 work TLS 並簽章（ADR 0021）：stdin 含有注入的憑證，沒有 work
	// TLS 時，經過的 hop 讀得到明文。
	//
	// 不設定 ttl，送出的逾時由上面的 ctx 控制：receptor v1.6.11 在有 ttl 時
	// 以背景 goroutine 監看過期，與之後的 Release 有 data race（remoteUnit
	// 的 topJC）。
	unit, err := e.n.w.AllocateRemoteUnit(e.t.Node, e.t.WorkType, id, tlsClientName, "", true, nil)
	if err != nil {
		return nil, fmt.Errorf("receptor: allocate unit: %w", err)
	}
	w := &work{n: e.n, id: unit.ID(), dir: unit.UnitDir()}

	err = writeStdin(w.dir, job)
	if err == nil {
		err = accepted(e.n.w.StartUnit(w.id))
	}
	if err == nil {
		err = w.waitStarted(ctx)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("receptor: submit unit %s: %w", w.id, err), w.cleanup(ctx))
	}
	return w, nil
}

// cleanup 清除 Submit 失敗的 unit。執行節點還沒收下工作時，receptor 只在
// 本機同步刪除目錄，不需要連線，因此節點停止或 Close 中也可以清除；已經
// 收下時才走一般的 Release。
func (w *work) cleanup(ctx context.Context) error {
	st, err := w.n.w.UnitStatus(w.id)
	if red, ok := extraData(st); err == nil && ok && !red.RemoteStarted {
		if err := w.n.w.ReleaseUnit(w.id, false); err != nil {
			return fmt.Errorf("receptor: release unit %s: %w", w.id, err)
		}
		return nil
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return w.Release(rctx)
}

func extraData(st *workceptor.StatusFileData) (*workceptor.RemoteExtraData, bool) {
	if st == nil {
		return nil, false
	}
	red, ok := st.ExtraData.(*workceptor.RemoteExtraData)
	return red, ok
}

// writeStdin 與 receptor control service 的 work submit 相同：把工作寫到
// unit 目錄的 stdin 檔，StartUnit 時送到執行節點。
func writeStdin(dir string, job runner.Job) error {
	f, err := os.OpenFile(filepath.Join(dir, "stdin"), //nolint:gosec // dir 是 workceptor 配置的 unit 目錄
		os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := runner.Transmit(f, job); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// accepted 把 ErrPending 視為已受理：StartUnit、CancelUnit、ReleaseUnit 第一次
// 連不上執行節點時回傳 ErrPending，並在背景重試，unit 的狀態才是準確的。
func accepted(err error) error {
	if errors.Is(err, workceptor.ErrPending) {
		return nil
	}
	return err
}

type work struct {
	n   *Node
	id  string
	dir string // 本機的 unit 目錄

	mu      sync.Mutex
	release *release       // Release 開始後不為 nil
	cancels sync.WaitGroup // 進行中的 CancelUnit，在 release 為 nil 時加入；release 要等它們結束
}

// release 是進行中或已完成的 Release。
type release struct {
	done chan struct{} // 結束後關閉
	err  error         // done 關閉後才可讀；nil 表示執行節點已釋放，本機的 unit 目錄也已刪除
}

var _ executor.Work = (*work)(nil)

func (w *work) ID() string { return w.id }

func (w *work) isReleased() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.release != nil
}

// waitStarted 等到執行節點收下工作（RemoteStarted）。
func (w *work) waitStarted(ctx context.Context) error {
	return poll(ctx, pollInterval, func() (bool, error) {
		st, err := w.n.w.UnitStatus(w.id)
		if err != nil {
			return false, err
		}
		if red, ok := extraData(st); ok && red.RemoteStarted {
			return true, nil
		}
		if st.State == workceptor.WorkStateFailed || st.State == workceptor.WorkStateCanceled {
			return false, fmt.Errorf("unit %s: %s", workceptor.WorkStateToString(st.State), st.Detail)
		}
		return false, nil
	})
}

func (w *work) Status(context.Context) (executor.Status, error) {
	if w.isReleased() {
		return executor.Status{}, executor.ErrReleased
	}
	st, err := w.n.w.UnitStatus(w.id)
	if err != nil {
		return executor.Status{}, fmt.Errorf("receptor: status of unit %s: %w", w.id, err)
	}
	return executor.Status{State: state(st.State), Detail: st.Detail}, nil
}

func state(s int) executor.State {
	switch s {
	case workceptor.WorkStatePending:
		return executor.Pending
	case workceptor.WorkStateRunning:
		return executor.Running
	case workceptor.WorkStateSucceeded:
		return executor.Succeeded
	case workceptor.WorkStateCanceled:
		return executor.Canceled
	default:
		return executor.Failed
	}
}

// Results 從頭讀取執行節點複製回來的 stdout。
//
// receptor 的 GetResults 只在 unit Succeeded／Failed 且讀完時才結束，Canceled
// 不算結束；這裡另外輪詢狀態，Canceled 且讀完已複製的內容時以 io.EOF 結束。
// 每次讀取使用自己的 ctx，Close 時取消，避免上游讀檔的 goroutine 與 fd 留著。
func (w *work) Results(ctx context.Context) (io.ReadCloser, error) {
	if w.isReleased() {
		return nil, executor.ErrReleased
	}
	if err := w.n.stopErr(); err != nil {
		return nil, err
	}
	rctx, cancel := context.WithCancel(ctx)
	chunks, err := w.n.w.GetResults(rctx, w.id, 0)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("receptor: results of unit %s: %w", w.id, err)
	}
	pr, pw := io.Pipe()
	// ctx 結束時讓阻塞中的 Write 與 Read 都返回。
	stop := context.AfterFunc(rctx, func() { pw.CloseWithError(context.Cause(rctx)) })
	go func() {
		defer stop()
		defer cancel()
		t := time.NewTicker(pollInterval)
		defer t.Stop()
		var read int64
		for {
			select {
			case b, ok := <-chunks:
				if !ok {
					if err := rctx.Err(); err != nil {
						pw.CloseWithError(context.Cause(rctx))
					} else {
						_ = pw.Close()
					}
					return
				}
				read += int64(len(b))
				if _, err := pw.Write(b); err != nil {
					return
				}
			case <-w.n.ctx.Done():
				// 節點停止後結果不會再增加。
				pw.CloseWithError(fmt.Errorf("receptor: results of unit %s: %w", w.id, w.n.stopErr()))
				return
			case <-t.C:
				if w.isReleased() {
					// release 後 unit 目錄會被刪除，上游的讀取會自行結束；
					// 這時查詢狀態只會產生錯誤 log。
					continue
				}
				st, err := w.n.w.UnitStatus(w.id)
				if err == nil && st.State == workceptor.WorkStateCanceled && read >= st.StdoutSize {
					_ = pw.Close()
					return
				}
			case <-rctx.Done():
				return
			}
		}
	}()
	return &results{PipeReader: pr, cancel: cancel}, nil
}

type results struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (r *results) Close() error {
	r.cancel()
	return r.PipeReader.Close()
}

func (w *work) Cancel(ctx context.Context) error {
	if w.isReleased() {
		return executor.ErrReleased
	}
	st, err := w.n.w.UnitStatus(w.id)
	if err != nil {
		return fmt.Errorf("receptor: cancel unit %s: %w", w.id, err)
	}
	if !state(st.State).Done() {
		if err := w.n.stopErr(); err != nil {
			return err
		}
	}
	if state(st.State).Done() {
		return nil
	}
	// CancelUnit 不接受 ctx，連線沒有回應時可能等很久。
	result := make(chan error, 1)
	w.mu.Lock()
	if w.release != nil {
		w.mu.Unlock()
		return executor.ErrReleased
	}
	w.cancels.Go(func() { result <- accepted(w.n.w.CancelUnit(w.id)) })
	w.mu.Unlock()
	select {
	case err = <-result:
	case <-ctx.Done():
		err = context.Cause(ctx)
	}
	if err != nil {
		return fmt.Errorf("receptor: cancel unit %s: %w", w.id, err)
	}
	return nil
}

// Release 釋放執行節點與本機的 unit（執行中的工作會先停止），並等本機的
// unit 目錄（含 stdin）刪除，或 ctx 結束。
//
// remote unit 的 release 是非同步的：執行節點上的 unit 釋放後，receptor 才在
// 背景刪除本機目錄。執行節點連不上時，receptor 會持續重試；ctx 結束時回傳
// 錯誤，但 release 仍在背景進行，Node.Close 會等它完成，再呼叫 Release 也會
// 繼續等待。節點在完成前停止時回傳 ErrClosed 或 ErrNodeStopped。執行節點沒有
// 確認釋放時，仍會刪除本機目錄，但回傳錯誤：執行節點上的工作可能還在執行，要以
// Node.ReleaseAbandoned 清除。
func (w *work) Release(ctx context.Context) error {
	w.mu.Lock()
	r := w.release
	if r == nil {
		if err := w.n.beginRelease(); err != nil {
			w.mu.Unlock()
			return fmt.Errorf("receptor: release unit %s: %w", w.id, err)
		}
		r = &release{done: make(chan struct{})}
		w.release = r
		go w.doRelease(r)
	}
	w.mu.Unlock()

	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
		return fmt.Errorf("receptor: release unit %s: still on disk: %w", w.id, context.Cause(ctx))
	}
}

func (w *work) doRelease(r *release) {
	defer w.n.releases.Done()
	defer close(r.done)

	w.cancels.Wait()
	err := accepted(w.n.w.ReleaseUnit(w.id, false))
	unconfirmed := err
	if err != nil && isUnknownUnit(err) {
		unconfirmed = nil // 已經不存在
	}
	if err != nil {
		// 本機已經沒有這個 unit（例如已被其他人 release）時，目錄也不在了。
		// 其他錯誤是執行節點拒絕，或送出後沒有收到回應：receptor 這時不會刪除
		// 本機目錄，改用 force release（嘗試一次執行節點，然後一定刪除本機目錄）。
		// force release 不回報執行節點的結果，所以保留原本的錯誤。
		if exists, _ := dirExists(w.dir); exists {
			currentLogger().Warn("releasing unit on the execution node failed; removing it locally",
				"unit", w.id, "err", err)
			if err := w.n.w.ReleaseUnit(w.id, true); err != nil {
				currentLogger().Error("force release unit", "unit", w.id, "err", err)
			}
		}
	}

	// 節點停止後 receptor 不會再刪除目錄，由呼叫端刪除整個 data dir。
	err = poll(w.n.ctx, 100*time.Millisecond, func() (bool, error) {
		exists, err := dirExists(w.dir)
		return !exists, err
	})
	if err != nil {
		if stop := w.n.stopErr(); stop != nil {
			err = stop
		}
		r.err = fmt.Errorf("receptor: release unit %s: still on disk: %w", w.id, err)
		return
	}
	if unconfirmed != nil {
		r.err = fmt.Errorf("receptor: release unit %s: not confirmed by the execution node: %w", w.id, unconfirmed)
	}
}
