// Package executortest 提供測試用的執行器：在本機以子行程執行
// `ansible-runner worker`，不經過 receptor 或 Kubernetes。
//
// 只用於測試（例如在 receptor PoC 之前驗證 runner 與 job 控制）。正式環境的
// 控制平面不執行 EE（見 ADR 0004），不可在 serve 中使用。
package executortest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
)

// cancelGracePeriod 是 Cancel 送出 SIGTERM 後，等待 worker 自行結束的時間。
const cancelGracePeriod = 10 * time.Second

// Local 在本機執行 worker 的執行器。
type Local struct {
	// Command 是 worker 的指令，例如 ["ansible-runner", "worker"]。
	Command []string
	// Dir 是存放 worker 輸出的目錄；空字串表示 os.TempDir()。
	Dir string
}

var _ executor.Executor = (*Local)(nil)

// Submit 啟動 worker，並在背景以 runner.Transmit 送出 job。
func (l *Local) Submit(ctx context.Context, job runner.Job) (executor.Work, error) {
	if len(l.Command) == 0 {
		return nil, errors.New("executortest: command is required")
	}
	out, err := os.CreateTemp(l.Dir, "playcue-work-*.out")
	if err != nil {
		return nil, fmt.Errorf("executortest: create output file: %w", err)
	}

	// worker 的生命週期不隨 Submit 的 ctx 結束，以 Cancel／Release 控制。
	cmd := exec.CommandContext(context.WithoutCancel(ctx), l.Command[0], l.Command[1:]...) //nolint:gosec // 只用於測試，指令由測試指定
	cmd.Stdout = out
	w := &work{out: out.Name(), cmd: cmd, done: make(chan struct{})}
	cmd.Stderr = &w.stderr
	stdin, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	_ = out.Close() // 子行程有自己的 fd
	if err != nil {
		_ = os.Remove(out.Name())
		return nil, fmt.Errorf("executortest: start worker: %w", err)
	}
	w.status = executor.Status{State: executor.Running}

	go func() {
		err := runner.Transmit(stdin, job)
		w.setTransmitErr(errors.Join(err, stdin.Close()))
	}()
	go w.wait()
	return w, nil
}

type work struct {
	out  string // worker 輸出的檔案
	cmd  *exec.Cmd
	done chan struct{} // worker 結束時關閉

	mu          sync.Mutex
	stderr      bytes.Buffer // 由 cmd 寫入；只在 done 之後讀取
	status      executor.Status
	transmitErr error
	canceled    bool
	released    bool
}

func (w *work) ID() string { return fmt.Sprintf("local-%d", w.cmd.Process.Pid) }

func (w *work) setTransmitErr(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.transmitErr = err
}

func (w *work) wait() {
	err := w.cmd.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.canceled:
		w.status = executor.Status{State: executor.Canceled, Detail: exitDetail(err)}
	case err != nil:
		detail := exitDetail(err)
		if w.transmitErr != nil {
			detail += "; transmit: " + w.transmitErr.Error()
		}
		if s := bytes.TrimSpace(w.stderr.Bytes()); len(s) > 0 {
			detail += "; stderr: " + string(s[max(0, len(s)-500):])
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

func (w *work) Status(context.Context) (executor.Status, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.released {
		return executor.Status{}, executor.ErrReleased
	}
	return w.status, nil
}

func (w *work) Results(ctx context.Context) (io.ReadCloser, error) {
	w.mu.Lock()
	released := w.released
	w.mu.Unlock()
	if released {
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
	if w.released {
		w.mu.Unlock()
		return executor.ErrReleased
	}
	if w.status.State.Done() {
		w.mu.Unlock()
		return nil
	}
	w.canceled = true
	w.mu.Unlock()

	// 與 receptor 相同，先讓 worker 自行中止 ansible-playbook，逾時才強制結束。
	if err := w.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("executortest: cancel: %w", err)
	}
	go func() {
		select {
		case <-w.done:
		case <-time.After(cancelGracePeriod):
			_ = w.cmd.Process.Kill()
		}
	}()
	return nil
}

func (w *work) Release(context.Context) error {
	w.mu.Lock()
	if w.released {
		w.mu.Unlock()
		return nil
	}
	w.released = true
	w.mu.Unlock()

	select {
	case <-w.done:
	default:
		_ = w.cmd.Process.Kill()
		<-w.done
	}
	if err := os.Remove(w.out); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("executortest: remove results: %w", err)
	}
	return nil
}

// followReader 從頭讀取 worker 的輸出檔；讀到檔尾而 worker 尚未結束時，
// 等待新的內容（類似 tail -f），worker 結束且讀完後回傳 io.EOF。
type followReader struct {
	ctx  context.Context
	f    *os.File
	done <-chan struct{}
}

const pollInterval = 20 * time.Millisecond

func (r *followReader) Read(p []byte) (int, error) {
	for {
		n, err := r.f.Read(p)
		if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
			return n, err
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
		case <-time.After(pollInterval):
		}
	}
}

func (r *followReader) Close() error { return r.f.Close() }
