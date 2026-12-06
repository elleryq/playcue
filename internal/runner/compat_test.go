package runner

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
)

// EnvWorker 是執行 `ansible-runner worker` 的指令，用於與上游的相容測試，例如：
//
//	PLAYCUE_TEST_RUNNER_WORKER="ansible-runner worker"
//	PLAYCUE_TEST_RUNNER_WORKER="docker run --rm -i quay.io/ansible/awx-ee:latest ansible-runner worker"
//
// 未設定時略過相容測試。
const EnvWorker = "PLAYCUE_TEST_RUNNER_WORKER"

// runWorker 把 job 以 Transmit 送進實際的 worker，再以 Process 解析輸出。
func runWorker(t *testing.T, job Job) (Result, []Event) {
	t.Helper()
	argv := strings.Fields(os.Getenv(EnvWorker))
	if len(argv) == 0 {
		t.Skipf("%s is not set; skipping compatibility test with ansible-runner worker", EnvWorker)
	}
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	sent := make(chan error, 1)
	go func() {
		err := Transmit(stdin, job)
		sent <- errors.Join(err, stdin.Close())
	}()

	var events []Event
	res, perr := Process(stdout, Handler{Event: func(e Event) error {
		events = append(events, e)
		return nil
	}})
	_, _ = io.Copy(io.Discard, stdout)
	werr := cmd.Wait()
	if err := <-sent; err != nil {
		t.Fatalf("transmit: %v", err)
	}
	// playbook 失敗時 worker 也會以非 0 結束（rc 與 ansible-playbook 相同），
	// 結果以串流中的 status 與 rc 為準，只有串流本身有問題才算失敗。
	if _, isExit := errors.AsType[*exec.ExitError](werr); werr != nil && !isExit {
		t.Fatalf("worker: %v\nstderr:\n%s", werr, stderr.String())
	}
	if perr != nil {
		t.Fatalf("process: %v; worker: %v\nstderr:\n%s", perr, werr, stderr.String())
	}
	return res, events
}

func compatPDD() fstest.MapFS {
	return fstest.MapFS{
		"project/hello.yml": {Mode: 0o644, Data: []byte(`- hosts: all
  gather_facts: false
  tasks:
    - name: greet
      ansible.builtin.debug:
        msg: "hello {{ greeting_target }}"
    - name: run a script that must keep its executable bit
      ansible.builtin.command: "{{ playbook_dir }}/run.sh"
      register: script
      changed_when: false
    - name: show script output
      ansible.builtin.debug:
        msg: "{{ script.stdout }}"
`)},
		"project/run.sh":   {Mode: 0o755, Data: []byte("#!/bin/sh\necho script-ran\n")},
		"project/site.yml": {Mode: fs.ModeSymlink | 0o777, Data: []byte("hello.yml")},
		"project/fail.yml": {Mode: 0o644, Data: []byte(`- hosts: all
  gather_facts: false
  tasks:
    - ansible.builtin.fail:
        msg: failed on purpose
`)},
		"inventory/hosts": {Mode: 0o644, Data: []byte("localhost ansible_connection=local ansible_python_interpreter=auto_silent\n")},
	}
}

func stdoutOf(events []Event) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString(e.Stdout)
		b.WriteString("\n")
	}
	return b.String()
}

func TestCompatWorkerSuccessful(t *testing.T) {
	res, events := runWorker(t, Job{
		Kwargs: map[string]any{
			"ident":     "compat-ok",
			"playbook":  "site.yml", // symlink，worker 端必須還原成 symlink
			"extravars": map[string]any{"greeting_target": "playcue"},
		},
		PrivateDataDir: compatPDD(),
	})
	if res.Status.Status != "successful" || res.RC == nil || *res.RC != 0 {
		t.Fatalf("status = %+v, rc = %v\n%s", res.Status, res.RC, stdoutOf(events))
	}
	out := stdoutOf(events)
	for _, want := range []string{"hello playcue", "script-ran"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
	for i, e := range events {
		if e.Counter != int64(i+1) || e.RunnerIdent != "compat-ok" {
			t.Errorf("event %d: counter %d ident %q", i, e.Counter, e.RunnerIdent)
		}
	}
}

func TestCompatWorkerFailed(t *testing.T) {
	res, events := runWorker(t, Job{
		Kwargs:         map[string]any{"ident": "compat-fail", "playbook": "fail.yml"},
		PrivateDataDir: compatPDD(),
	})
	if res.Status.Status != "failed" || res.RC == nil || *res.RC != 2 {
		t.Errorf("status = %+v, rc = %v\n%s", res.Status, res.RC, stdoutOf(events))
	}
}
