package executortest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
)

// 假的 worker：測試執行檔本身以 PLAYCUE_FAKE_WORKER 指定的模式執行。
const (
	envFakeWorker  = "PLAYCUE_FAKE_WORKER"
	envFakeStream  = "PLAYCUE_FAKE_STREAM"  // replay 模式輸出的串流檔（絕對路徑）
	envFakePidFile = "PLAYCUE_FAKE_PIDFILE" // grandchild 模式寫入子行程 PID 的檔案
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(envFakeWorker); mode != "" {
		os.Exit(fakeWorker(mode))
	}
	os.Exit(m.Run())
}

// fakeWorker 模擬 `ansible-runner worker`。
func fakeWorker(mode string) int {
	// 讀完 transmit 串流，並確認格式。
	in, _ := io.ReadAll(os.Stdin)
	if !bytes.HasPrefix(in, []byte(`{"kwargs":`)) || !bytes.HasSuffix(in, []byte(`{"eof":true}`+"\n")) {
		fmt.Fprintf(os.Stderr, "unexpected transmit stream: %.80q", in)
		return 4
	}
	switch mode {
	case "replay": // 輸出上游 worker 實際的串流
		f, err := os.Open(os.Getenv(envFakeStream))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 5
		}
		_, _ = io.Copy(os.Stdout, f)
		return 0
	case "crash":
		fmt.Fprintln(os.Stderr, "worker crashed")
		return 3
	case "hang": // 執行中，收到 SIGTERM 後以 canceled 結束
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM)
		fmt.Println(`{"status": "running", "runner_ident": "j"}`)
		<-sig
		fmt.Println(`{"status": "canceled", "runner_ident": "j"}`)
		fmt.Println(`{"eof": true}`)
		return 1
	case "ignore-term": // 不理會 SIGTERM
		signal.Ignore(syscall.SIGTERM)
		fmt.Println(`{"status": "running", "runner_ident": "j"}`)
		time.Sleep(time.Hour)
		return 0
	case "grandchild": // 啟動繼承 stdout／stderr 的子行程（像 ansible-playbook）
		signal.Ignore(syscall.SIGTERM)
		child := exec.CommandContext(context.Background(), "sleep", "300")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 7
		}
		_ = os.WriteFile(os.Getenv(envFakePidFile), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		fmt.Println(`{"status": "running", "runner_ident": "j"}`)
		time.Sleep(time.Hour)
		return 0
	}
	return 6
}

func fakeLocal(t *testing.T, mode string) *Local {
	t.Helper()
	stream, err := filepath.Abs("../../runner/testdata/worker-successful.stream")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(envFakeWorker, mode)
	t.Setenv(envFakeStream, stream)
	// -race 時，以 0 結束的行程預設會多等 1 秒。
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	return &Local{Command: []string{os.Args[0]}, Dir: t.TempDir()}
}

var testJob = runner.Job{
	Kwargs:         map[string]any{"ident": "j", "playbook": "hello.yml"},
	PrivateDataDir: fstest.MapFS{"project/hello.yml": {Data: []byte("- hosts: all\n")}},
}

const testTimeout = 30 * time.Second

func submit(t *testing.T, ex executor.Executor, job runner.Job) executor.Work {
	t.Helper()
	w, err := ex.Submit(t.Context(), executor.NewID(1), job)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		if err := w.Release(ctx); err != nil {
			t.Errorf("release: %v", err)
		}
	})
	return w
}

func process(t *testing.T, w executor.Work) (runner.Result, []runner.Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	r, err := w.Results(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	var events []runner.Event
	res, err := runner.Process(r, runner.Handler{Event: func(e runner.Event) error {
		events = append(events, e)
		return nil
	}})
	if err != nil {
		st, _ := w.Status(t.Context())
		t.Fatalf("process: %v (work status %+v)", err, st)
	}
	return res, events
}

func waitDone(t *testing.T, w executor.Work) executor.Status {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		st, err := w.Status(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if st.State.Done() {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("work did not finish")
	return executor.Status{}
}

// waitRunning 等到結果串流出現第一行（假 worker 的 running status）。
func waitRunning(t *testing.T, w executor.Work) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	r, err := w.Results(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := bufio.NewReader(r).ReadString('\n'); err != nil {
		t.Fatalf("waiting for worker to start: %v", err)
	}
}

// recv 從 ch 接收一個值，逾時則測試失敗。
func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for value")
		var zero T
		return zero
	}
}

func TestLocalReplay(t *testing.T) {
	w := submit(t, fakeLocal(t, "replay"), testJob)
	res, events := process(t, w)
	if res.Status.Status != "successful" || res.RC == nil || *res.RC != 0 || len(events) != 6 {
		t.Errorf("result = %+v, rc %v, events %d", res.Status, res.RC, len(events))
	}
	if st := waitDone(t, w); st.State != executor.Succeeded {
		t.Errorf("state = %+v", st)
	}
	if !strings.HasPrefix(w.ID(), "job1x") {
		t.Errorf("ID = %q", w.ID())
	}
}

// 結果可以重複讀取，每次都從頭開始（對應 receptor 斷線後重新讀取）。
func TestLocalResultsCanBeReread(t *testing.T) {
	w := submit(t, fakeLocal(t, "replay"), testJob)
	read := func() []byte {
		r, err := w.Results(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first, second := read(), read()
	if len(first) == 0 || !bytes.Equal(first, second) {
		t.Errorf("reads differ: %d vs %d bytes", len(first), len(second))
	}
}

func TestLocalWorkerCrash(t *testing.T) {
	w := submit(t, fakeLocal(t, "crash"), testJob)
	st := waitDone(t, w)
	if st.State != executor.Failed || !strings.Contains(st.Detail, "exit status 3") || !strings.Contains(st.Detail, "worker crashed") {
		t.Errorf("status = %+v", st)
	}
	// 串流沒有 eof，Process 回報錯誤。
	r, err := w.Results(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := runner.Process(r, runner.Handler{}); err == nil {
		t.Error("expected stream error")
	}
}

// 讀取結果時 worker 仍在執行，串流會等待新的內容；Cancel 後以 canceled 結束。
func TestLocalCancel(t *testing.T) {
	w := submit(t, fakeLocal(t, "hang"), testJob)
	r, err := w.Results(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	statuses := make(chan string, 10)
	done := make(chan error, 1)
	go func() {
		_, err := runner.Process(r, runner.Handler{Status: func(s runner.Status) error {
			statuses <- s.Status
			return nil
		}})
		done <- err
	}()
	if got := recv(t, statuses); got != "running" {
		t.Fatalf("first status = %q", got)
	}
	if err := w.Cancel(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, done); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, statuses); got != "canceled" {
		t.Errorf("final status = %q", got)
	}
	if st := waitDone(t, w); st.State != executor.Canceled {
		t.Errorf("state = %+v", st)
	}
	// 已結束的工作再取消不是錯誤。
	if err := w.Cancel(t.Context()); err != nil {
		t.Error(err)
	}
}

// worker 不理會 SIGTERM 時，寬限期過後強制結束。
func TestLocalCancelGracePeriod(t *testing.T) {
	l := fakeLocal(t, "ignore-term")
	l.CancelGracePeriod = 100 * time.Millisecond
	w := submit(t, l, testJob)
	waitRunning(t, w) // 假 worker 開始忽略 SIGTERM 之後才取消
	if err := w.Cancel(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.Cancel(t.Context()); err != nil { // 重複取消不是錯誤
		t.Fatal(err)
	}
	if st := waitDone(t, w); st.State != executor.Canceled || !strings.Contains(st.Detail, "killed") {
		t.Errorf("state = %+v", st)
	}
}

// Results 的 ctx 取消時，讀取以 ctx 的錯誤結束。
func TestLocalResultsContextCanceled(t *testing.T) {
	w := submit(t, fakeLocal(t, "ignore-term"), testJob)
	ctx, cancel := context.WithCancel(t.Context())
	r, err := w.Results(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	br := bufio.NewReader(r)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := br.ReadString('\n'); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// Release 會停止仍在執行的 worker 並刪除輸出；之後的呼叫回傳 ErrReleased。
func TestLocalRelease(t *testing.T) {
	l := fakeLocal(t, "ignore-term")
	w, err := l.Submit(t.Context(), executor.NewID(1), testJob)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(l.Dir); len(entries) != 0 {
		t.Errorf("output not removed: %v", entries)
	}
	if _, err := w.Status(t.Context()); !errors.Is(err, executor.ErrReleased) {
		t.Errorf("Status err = %v", err)
	}
	if _, err := w.Results(t.Context()); !errors.Is(err, executor.ErrReleased) {
		t.Errorf("Results err = %v", err)
	}
	if err := w.Cancel(t.Context()); !errors.Is(err, executor.ErrReleased) {
		t.Errorf("Cancel err = %v", err)
	}
	if err := w.Release(t.Context()); err != nil {
		t.Errorf("second Release: %v", err)
	}
}

// worker 的子行程繼承了 stdout／stderr 時，Release 不會被它拖住，
// 並且連同子行程一起結束。
func TestLocalReleaseKillsGrandchild(t *testing.T) {
	l := fakeLocal(t, "grandchild")
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv(envFakePidFile, pidFile)
	w, err := l.Submit(t.Context(), executor.NewID(1), testJob)
	if err != nil {
		t.Fatal(err)
	}

	var childPid int
	deadline := time.Now().Add(testTimeout)
	for childPid == 0 && time.Now().Before(deadline) {
		b, _ := os.ReadFile(pidFile)
		childPid, _ = strconv.Atoi(string(b))
		time.Sleep(20 * time.Millisecond)
	}
	if childPid == 0 {
		t.Fatal("grandchild did not start")
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := w.Release(ctx); err != nil {
		t.Fatalf("release: %v (after %v)", err, time.Since(start))
	}
	for time.Now().Before(deadline) {
		if err := syscall.Kill(childPid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("grandchild %d is still running", childPid)
}

// 多個 goroutine 同時讀取結果、查詢狀態、取消與釋放（以 -race 執行）。
func TestLocalConcurrentUse(t *testing.T) {
	w := submit(t, fakeLocal(t, "hang"), testJob)
	waitRunning(t, w)
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			r, err := w.Results(ctx)
			if errors.Is(err, executor.ErrReleased) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = r.Close() }()
			_, _ = io.Copy(io.Discard, r)
		})
		wg.Go(func() {
			for range 10 {
				_, _ = w.Status(ctx)
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	wg.Go(func() { _ = w.Cancel(ctx) })
	wg.Go(func() {
		time.Sleep(50 * time.Millisecond)
		_ = w.Release(ctx)
	})
	wg.Wait()
}

func TestLocalSubmitErrors(t *testing.T) {
	if _, err := (&Local{}).Submit(t.Context(), executor.NewID(1), testJob); err == nil {
		t.Error("expected error without command")
	}
	l := &Local{Command: []string{"/nonexistent/worker"}, Dir: t.TempDir()}
	if _, err := l.Submit(t.Context(), executor.NewID(1), testJob); err == nil {
		t.Error("expected error for missing command")
	}
	if entries, _ := os.ReadDir(l.Dir); len(entries) != 0 {
		t.Errorf("output file left behind: %v", entries)
	}
}

// job 無法送出時，Submit 回傳錯誤，並停止 worker、清除暫存檔。
func TestLocalSubmitTransmitError(t *testing.T) {
	l := fakeLocal(t, "ignore-term")
	bad := runner.Job{Kwargs: map[string]any{"keepalive_seconds": 1}, PrivateDataDir: testJob.PrivateDataDir}
	start := time.Now()
	if _, err := l.Submit(t.Context(), executor.NewID(1), bad); err == nil || !strings.Contains(err.Error(), "keepalive_seconds") {
		t.Errorf("err = %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Submit took %v", d)
	}
	if entries, _ := os.ReadDir(l.Dir); len(entries) != 0 {
		t.Errorf("output file left behind: %v", entries)
	}
}
