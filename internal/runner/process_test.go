package runner

import (
	"archive/zip"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

type recorder struct {
	statuses  []string
	events    []Event
	artifacts []string
}

func (r *recorder) handler() Handler {
	return Handler{
		Status: func(s Status) error { r.statuses = append(r.statuses, s.Status); return nil },
		Event:  func(e Event) error { r.events = append(r.events, e); return nil },
		Artifacts: func(zr *zip.Reader) error {
			for _, f := range zr.File {
				r.artifacts = append(r.artifacts, f.Name)
			}
			return nil
		},
	}
}

func processFile(t *testing.T, name string) (Result, *recorder) {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	var rec recorder
	res, err := Process(f, rec.handler())
	if err != nil {
		t.Fatalf("Process(%s): %v", name, err)
	}
	return res, &rec
}

// 解析上游 ansible-runner worker 實際的輸出（見 testdata/README.md）。
func TestProcessUpstreamSuccessful(t *testing.T) {
	res, rec := processFile(t, "worker-successful.stream")

	if want := []string{"starting", "running", "successful"}; !slices.Equal(rec.statuses, want) {
		t.Errorf("statuses = %v, want %v", rec.statuses, want)
	}
	if res.Status.Status != "successful" || res.Status.RunnerIdent != "job1" {
		t.Errorf("final status = %+v", res.Status)
	}
	if res.RC == nil || *res.RC != 0 {
		t.Errorf("rc = %v, want 0", res.RC)
	}

	var names []string
	for i, e := range rec.events {
		if e.Counter != int64(i+1) {
			t.Errorf("event %d counter = %d", i, e.Counter)
		}
		if e.UUID == "" || e.RunnerIdent != "job1" || len(e.Raw) == 0 {
			t.Errorf("event %d = %+v", i, e)
		}
		names = append(names, e.Event)
	}
	want := []string{"playbook_on_start", "playbook_on_play_start", "playbook_on_task_start", "runner_on_start", "runner_on_ok", "playbook_on_stats"}
	if !slices.Equal(names, want) {
		t.Errorf("events = %v, want %v", names, want)
	}
	if ok := rec.events[4]; !strings.Contains(ok.Stdout, "hello localhost") {
		t.Errorf("runner_on_ok stdout = %q", ok.Stdout)
	}
	for _, name := range []string{"rc", "status", "stdout", "command"} {
		if !slices.Contains(rec.artifacts, name) {
			t.Errorf("artifacts %v missing %s", rec.artifacts, name)
		}
	}
}

func TestProcessUpstreamFailedWithKeepalive(t *testing.T) {
	res, rec := processFile(t, "worker-failed.stream")
	if res.Status.Status != "failed" {
		t.Errorf("status = %q, want failed", res.Status.Status)
	}
	if res.RC == nil || *res.RC != 2 {
		t.Errorf("rc = %v, want 2", res.RC)
	}
	for _, e := range rec.events {
		if e.Event == "keepalive" {
			t.Error("keepalive must not be passed to the event handler")
		}
	}
	if !slices.ContainsFunc(rec.events, func(e Event) bool { return e.Event == "runner_on_failed" }) {
		t.Error("missing runner_on_failed event")
	}
}

// worker 自己出錯時以 status error 回報，Process 不回傳 error。
func TestProcessUpstreamWorkerError(t *testing.T) {
	res, rec := processFile(t, "worker-error.stream")
	if res.Status.Status != "error" || !strings.Contains(res.Status.JobExplanation, "Failed to extract private data directory") {
		t.Errorf("status = %+v", res.Status)
	}
	if res.Status.ResultTraceback == "" {
		t.Error("missing result_traceback")
	}
	if res.RC != nil || len(rec.events) != 0 {
		t.Errorf("rc = %v, events = %d", res.RC, len(rec.events))
	}
}

func TestProcessStreamErrors(t *testing.T) {
	tests := map[string]string{
		"ends before eof":   `{"status": "running"}` + "\n",
		"empty stream":      "",
		"invalid JSON":      "not json\n",
		"non-object JSON":   "42\n",
		"truncated zip":     `{"zipfile": 100}` + "\nAAAA",
		"negative zip size": `{"zipfile": -1}` + "\n",
		"invalid zip":       `{"zipfile": 10}` + "\nbm90IGEgemlw" + `{"eof": true}` + "\n",
		"bad status":        `{"status": 1}` + "\n",
		"artifacts too big": `{"zipfile": 1073741825}` + "\n",
	}
	for name, stream := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Process(strings.NewReader(stream), Handler{}); err == nil {
				t.Error("expected error")
			}
		})
	}
}

func TestProcessHandlerErrorStops(t *testing.T) {
	f, err := os.Open("testdata/worker-successful.stream")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	stop := errors.New("stop")
	n := 0
	_, err = Process(f, Handler{Event: func(Event) error {
		n++
		return stop
	}})
	if !errors.Is(err, stop) || n != 1 {
		t.Errorf("err = %v, events handled = %d", err, n)
	}
}

// 略過沒有 counter 或 uuid 的 event，與上游相同。
func TestProcessSkipsEventsWithoutCounterOrUUID(t *testing.T) {
	stream := `{"event": "x", "counter": 0, "uuid": "a"}` + "\n" +
		`{"event": "x", "counter": 1, "uuid": ""}` + "\n" +
		`{"event": "keepalive", "counter": 0, "uuid": 0}` + "\n" +
		`{"event": "ok", "counter": 2, "uuid": "b"}` + "\n" +
		`{"eof": true}` + "\n"
	var got []string
	if _, err := Process(strings.NewReader(stream), Handler{Event: func(e Event) error {
		got = append(got, e.Event)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"ok"}) {
		t.Errorf("events = %v", got)
	}
}

func TestProcessRejectsHugeLine(t *testing.T) {
	r := io.MultiReader(strings.NewReader(`{"event": "x", "stdout": "`), &repeatReader{b: 'a', n: maxLineSize + 1})
	if _, err := Process(r, Handler{}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("err = %v", err)
	}
}

type repeatReader struct {
	b byte
	n int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.n)
	for i := range n {
		p[i] = r.b
	}
	r.n -= n
	return n, nil
}

// 與上游 data.get('eof', False) 相同，eof 為假值時不結束。
func TestProcessEOFMustBeTruthy(t *testing.T) {
	for _, falsy := range []string{"false", "null", "0", `""`} {
		stream := `{"eof": ` + falsy + `}` + "\n" + `{"status": "successful"}` + "\n" + `{"eof": true}` + "\n"
		res, err := Process(strings.NewReader(stream), Handler{})
		if err != nil || res.Status.Status != "successful" {
			t.Errorf("eof=%s: status = %q, err = %v", falsy, res.Status.Status, err)
		}
	}
}

// status 的選用欄位型別不符時略過，不讓整個串流失敗。
func TestProcessLenientStatusFields(t *testing.T) {
	stream := `{"status": "starting", "runner_ident": "j", "env": {"A": 1}, "command": "not a list", "cwd": "/runner"}` + "\n" +
		`{"status": "successful", "runner_ident": 7}` + "\n" + `{"eof": true}` + "\n"
	var first Status
	res, err := Process(strings.NewReader(stream), Handler{Status: func(s Status) error {
		if s.Status == "starting" {
			first = s
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if first.RunnerIdent != "j" || first.Cwd != "/runner" || first.Env != nil || first.Command != nil {
		t.Errorf("starting = %+v", first)
	}
	if res.Status.Status != "successful" {
		t.Errorf("final = %+v", res.Status)
	}
}

// 錯誤訊息不包含 worker 輸出的原文（可能含有憑證）。
func TestProcessErrorDoesNotLeakLine(t *testing.T) {
	stream := `{"status": "starting", "env": {"PASSWORD": "s3cret"}` + "\n" // 缺少 }
	_, err := Process(strings.NewReader(stream), Handler{})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error leaks worker output: %v", err)
	}
	if !strings.Contains(err.Error(), "line 1") {
		t.Errorf("error should mention the line number: %v", err)
	}
}
