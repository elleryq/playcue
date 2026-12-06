package executortest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
)

// 假的 worker：測試執行檔本身以 PLAYCUE_FAKE_WORKER 指定的模式執行。
const envFakeWorker = "PLAYCUE_FAKE_WORKER"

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
		f, err := os.Open("../../runner/testdata/worker-successful.stream")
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
	}
	return 6
}

func fakeLocal(t *testing.T, mode string) *Local {
	t.Helper()
	t.Setenv(envFakeWorker, mode)
	return &Local{Command: []string{os.Args[0]}, Dir: t.TempDir()}
}

var testJob = runner.Job{
	Kwargs:         map[string]any{"ident": "j", "playbook": "hello.yml"},
	PrivateDataDir: fstest.MapFS{"project/hello.yml": {Data: []byte("- hosts: all\n")}},
}

func submit(t *testing.T, ex executor.Executor, job runner.Job) executor.Work {
	t.Helper()
	w, err := ex.Submit(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Release(context.Background()) })
	return w
}

func process(t *testing.T, w executor.Work) (runner.Result, []runner.Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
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
	deadline := time.Now().Add(30 * time.Second)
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

func TestLocalReplay(t *testing.T) {
	w := submit(t, fakeLocal(t, "replay"), testJob)
	res, events := process(t, w)
	if res.Status.Status != "successful" || res.RC == nil || *res.RC != 0 || len(events) != 6 {
		t.Errorf("result = %+v, rc %v, events %d", res.Status, res.RC, len(events))
	}
	if st := waitDone(t, w); st.State != executor.Succeeded {
		t.Errorf("state = %+v", st)
	}
	if !strings.HasPrefix(w.ID(), "local-") {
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
	if got := <-statuses; got != "running" {
		t.Fatalf("first status = %q", got)
	}
	if err := w.Cancel(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := <-statuses; got != "canceled" {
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
	w, err := l.Submit(t.Context(), testJob)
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
	if err := w.Release(t.Context()); err != nil {
		t.Errorf("second Release: %v", err)
	}
}

func TestLocalSubmitErrors(t *testing.T) {
	if _, err := (&Local{}).Submit(t.Context(), testJob); err == nil {
		t.Error("expected error without command")
	}
	l := &Local{Command: []string{"/nonexistent/worker"}, Dir: t.TempDir()}
	if _, err := l.Submit(t.Context(), testJob); err == nil {
		t.Error("expected error for missing command")
	}
	if entries, _ := os.ReadDir(l.Dir); len(entries) != 0 {
		t.Errorf("output file left behind: %v", entries)
	}
}
