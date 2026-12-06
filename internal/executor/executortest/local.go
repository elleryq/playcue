// Package executortest 提供測試用的執行器：在本機以子行程執行
// `ansible-runner worker`，不經過 receptor 或 Kubernetes。
//
// 只用於測試（例如在 receptor PoC 之前驗證 runner 與 job 控制）。正式環境的
// 控制平面不執行 EE（見 ADR 0004），不可在 serve 中使用。
package executortest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
)

// DefaultCancelGracePeriod 是 Cancel 送出 SIGTERM 後，等待 worker 自行結束的預設時間。
const DefaultCancelGracePeriod = 10 * time.Second

// Local 在本機執行 worker 的執行器。
type Local struct {
	// Command 是 worker 的指令，例如 ["ansible-runner", "worker"]。
	Command []string
	// Dir 是存放 worker 輸出的目錄；空字串表示 os.TempDir()。
	Dir string
	// CancelGracePeriod 是 Cancel 後等待 worker 自行結束的時間，逾時則強制
	// 結束整個 process group；零值表示 DefaultCancelGracePeriod。
	CancelGracePeriod time.Duration
}

var _ executor.Executor = (*Local)(nil)

// Submit 啟動 worker，並以 runner.Transmit 送出 job；回傳時 job 已完整送出。
// 送出失敗時會停止 worker、清除暫存檔並回傳錯誤。
func (l *Local) Submit(ctx context.Context, job runner.Job) (executor.Work, error) {
	if len(l.Command) == 0 {
		return nil, errors.New("executortest: command is required")
	}
	w := &work{grace: l.CancelGracePeriod, done: make(chan struct{})}
	if w.grace <= 0 {
		w.grace = DefaultCancelGracePeriod
	}

	// stdout 與 stderr 都寫到檔案而不是 pipe：Wait 只等 worker 本身結束，
	// 不會被繼承了 fd 的子行程（ansible-playbook 等）拖住。
	out, err := os.CreateTemp(l.Dir, "playcue-work-*.out")
	if err != nil {
		return nil, fmt.Errorf("executortest: create output file: %w", err)
	}
	w.out = out.Name()
	w.errFile = strings.TrimSuffix(w.out, ".out") + ".err"
	stderr, err := os.Create(w.errFile)
	if err != nil {
		_ = out.Close()
		_ = w.removeFiles() // 回報建立失敗的原因即可
		return nil, fmt.Errorf("executortest: create stderr file: %w", err)
	}

	// worker 的生命週期不隨 Submit 的 ctx 結束，以 Cancel／Release 控制。
	cmd := exec.CommandContext(context.WithoutCancel(ctx), l.Command[0], l.Command[1:]...) //nolint:gosec // 只用於測試，指令由測試指定
	cmd.Stdout = out
	cmd.Stderr = stderr
	// worker 自成一個 process group，停止時連同它的子行程一起結束。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	w.cmd = cmd
	stdin, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	_ = out.Close() // 子行程有自己的 fd
	_ = stderr.Close()
	if err != nil {
		_ = w.removeFiles() // 回報啟動失敗的原因即可
		return nil, fmt.Errorf("executortest: start worker: %w", err)
	}
	w.status = executor.Status{State: executor.Running}
	go w.wait()

	// ctx 在送出途中取消時，停止 worker 讓寫入結束。
	stop := context.AfterFunc(ctx, w.killGroup)
	err = errors.Join(runner.Transmit(stdin, job), stdin.Close())
	stop()
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = w.Release(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("executortest: submit: %w", err)
	}
	return w, nil
}

type work struct {
	out     string // worker 的 stdout
	errFile string // worker 的 stderr
	cmd     *exec.Cmd
	grace   time.Duration
	done    chan struct{} // worker 結束時關閉

	mu       sync.Mutex
	status   executor.Status
	canceled bool
	released bool
	timer    *time.Timer // Cancel 的寬限期
}

func (w *work) ID() string { return "local-" + strings.TrimSuffix(filepath.Base(w.out), ".out") }

func (w *work) wait() {
	err := w.cmd.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
	}
	switch {
	case w.canceled:
		// 取消後即使 worker 剛好以 0 結束，也視為 Canceled：呼叫端要求停止，
		// 結果可能不完整。
		w.status = executor.Status{State: executor.Canceled, Detail: exitDetail(err)}
	case err != nil:
		detail := exitDetail(err)
		if tail := fileTail(w.errFile, 500); tail != "" {
			detail += "; stderr: " + tail
		}
		w.status = executor.Status{State: executor.Failed, Detail: detail}
	default:
		w.status = executor.Status{State: executor.Succeeded, Detail: "exit status 0"}
	}
	close(w.done)
}

func exitDetail(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// fileTail 回傳檔案最後 n 個位元組（去除前後空白）。
func fileTail(path string, n int64) string {
	f, err := os.Open(path) //nolint:gosec // 路徑是 Submit 自己建立的暫存檔
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err == nil && info.Size() > n {
		_, _ = f.Seek(-n, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	return strings.TrimSpace(string(b))
}

// killGroup 強制結束 worker 與它的子行程。worker 已結束時不做任何事。
func (w *work) killGroup() {
	select {
	case <-w.done:
		return
	default:
	}
	_ = syscall.Kill(-w.cmd.Process.Pid, syscall.SIGKILL)
}

func (w *work) Status(context.Context) (executor.Status, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.released {
		return executor.Status{}, executor.ErrReleased
	}
	return w.status, nil
}

func (w *work) Results(ctx context.Context) (io.ReadCloser, error) {
	// 持有鎖直到開檔完成，避免與 Release 刪除檔案互相競爭。
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.released {
		return nil, executor.ErrReleased
	}
	f, err := os.Open(w.out)
	if err != nil {
		return nil, fmt.Errorf("executortest: open results: %w", err)
	}
	return &followReader{ctx: ctx, f: f, done: w.done}, nil
}

func (w *work) Cancel(context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.released {
		return executor.ErrReleased
	}
	if w.canceled || w.status.State.Done() {
		return nil
	}
	w.canceled = true

	// 與 receptor 相同，先讓 worker 自行中止 ansible-playbook，逾時才強制結束。
	// SIGTERM 只送給 worker：ansible-runner 會自行停止它的子行程並送出結果。
	if err := w.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("executortest: cancel: %w", err)
	}
	w.timer = time.AfterFunc(w.grace, w.killGroup)
	return nil
}

func (w *work) Release(ctx context.Context) error {
	w.mu.Lock()
	if w.released {
		w.mu.Unlock()
		return nil
	}
	w.released = true
	w.mu.Unlock()

	w.killGroup()
	select {
	case <-w.done:
	case <-ctx.Done():
		return fmt.Errorf("executortest: release: %w", ctx.Err())
	}
	return w.removeFiles()
}

func (w *work) removeFiles() error {
	var errs []error
	for _, p := range []string{w.out, w.errFile} {
		if p == "" {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("executortest: remove output: %w", err)
	}
	return nil
}

// followReader 從頭讀取 worker 的輸出檔；讀到檔尾而 worker 尚未結束時，
// 等待新的內容（類似 tail -f），worker 結束且讀完後回傳 io.EOF。
type followReader struct {
	ctx   context.Context
	f     *os.File
	done  <-chan struct{}
	timer *time.Timer
}

const pollInterval = 20 * time.Millisecond

func (r *followReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		n, err := r.f.Read(p)
		if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
			return n, err
		}
		if r.timer == nil {
			r.timer = time.NewTimer(pollInterval)
		} else {
			r.timer.Reset(pollInterval)
		}
		select {
		case <-r.done:
			// worker 結束後可能還有最後寫入的內容，再讀一次。
			n, err := r.f.Read(p)
			if n > 0 {
				return n, nil
			}
			if err == nil {
				err = io.EOF
			}
			return 0, err
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-r.timer.C:
		}
	}
}

func (r *followReader) Close() error {
	if r.timer != nil {
		r.timer.Stop()
	}
	return r.f.Close()
}
