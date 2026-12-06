package executortest

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
)

// 與實際的 ansible-runner worker 的相容測試，指令由 PLAYCUE_TEST_RUNNER_WORKER
// 指定（與 internal/runner 的相容測試相同），未設定時略過。
func realLocal(t *testing.T) *Local {
	t.Helper()
	argv := strings.Fields(os.Getenv("PLAYCUE_TEST_RUNNER_WORKER"))
	if len(argv) == 0 {
		t.Skip("PLAYCUE_TEST_RUNNER_WORKER is not set; skipping compatibility test with ansible-runner worker")
	}
	return &Local{Command: argv, Dir: t.TempDir()}
}

var compatPDD = fstest.MapFS{
	"project/hello.yml": {Mode: 0o644, Data: []byte(`- hosts: all
  gather_facts: false
  tasks:
    - ansible.builtin.debug:
        msg: hello from executortest
`)},
	"project/slow.yml": {Mode: 0o644, Data: []byte(`- hosts: all
  gather_facts: false
  tasks:
    - ansible.builtin.debug:
        msg: started
    - ansible.builtin.pause:
        seconds: 60
`)},
	"inventory/hosts": {Mode: 0o644, Data: []byte("localhost ansible_connection=local ansible_python_interpreter=auto_silent\n")},
}

func TestCompatLocalSuccessful(t *testing.T) {
	w := submit(t, realLocal(t), runner.Job{
		Kwargs:         map[string]any{"ident": "exec-ok", "playbook": "hello.yml"},
		PrivateDataDir: compatPDD,
	})
	res, events := process(t, w)
	if res.Status.Status != "successful" || res.RC == nil || *res.RC != 0 {
		t.Fatalf("result = %+v, rc %v", res.Status, res.RC)
	}
	var out strings.Builder
	for _, e := range events {
		out.WriteString(e.Stdout)
	}
	if !strings.Contains(out.String(), "hello from executortest") {
		t.Errorf("stdout:\n%s", out.String())
	}
	if st := waitDone(t, w); st.State != executor.Succeeded {
		t.Errorf("state = %+v", st)
	}
}

// 取消執行中的 playbook：worker 收到 SIGTERM 後中止 ansible-playbook，
// 結果串流以 canceled 結束。
func TestCompatLocalCancel(t *testing.T) {
	w := submit(t, realLocal(t), runner.Job{
		Kwargs:         map[string]any{"ident": "exec-cancel", "playbook": "slow.yml"},
		PrivateDataDir: compatPDD,
	})
	r, err := w.Results(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	canceled := false
	res, err := runner.Process(r, runner.Handler{Event: func(e runner.Event) error {
		if !canceled && strings.Contains(e.Stdout, "started") {
			canceled = true
			return w.Cancel(t.Context())
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !canceled {
		t.Fatal("playbook never started")
	}
	if res.Status.Status != "canceled" {
		t.Errorf("final status = %+v", res.Status)
	}
	if st := waitDone(t, w); st.State != executor.Canceled {
		t.Errorf("state = %+v", st)
	}
}
