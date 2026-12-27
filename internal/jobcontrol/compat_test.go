package jobcontrol

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/executor/executortest"
	"github.com/elleryq/playcue/internal/runner"
)

var compatPDD = fstest.MapFS{
	"project/hello.yml": {Mode: 0o644, Data: []byte("- hosts: all\n  gather_facts: false\n  tasks:\n    - ansible.builtin.debug:\n        msg: hello\n")},
	"project/fail.yml":  {Mode: 0o644, Data: []byte("- hosts: all\n  gather_facts: false\n  tasks:\n    - ansible.builtin.fail:\n")},
	"project/slow.yml":  {Mode: 0o644, Data: []byte("- hosts: all\n  gather_facts: false\n  tasks:\n    - ansible.builtin.pause:\n        seconds: 120\n")},
	"inventory/hosts":   {Mode: 0o644, Data: []byte("localhost ansible_connection=local ansible_python_interpreter=auto_silent\n")},
}

// playbook 以工作的名稱當作 playbook。
func playbook(_ context.Context, j job.Job) (*Prepared, error) {
	return &Prepared{
		Job: runner.Job{
			Kwargs:         map[string]any{"ident": j.WorkUnitID, "playbook": j.Name + ".yml", "envvars": map[string]string{"DEMO_TOKEN": "hunter2"}},
			PrivateDataDir: compatPDD,
		},
		Secrets: []string{"hunter2"},
	}, nil
}

// 以實際的 ansible-runner worker 執行成功、失敗與取消的工作，指令由 PLAYCUE_TEST_RUNNER_WORKER 指定，未設定時略過。
func TestCompatJobs(t *testing.T) {
	argv := strings.Fields(os.Getenv("PLAYCUE_TEST_RUNNER_WORKER"))
	if len(argv) == 0 {
		t.Skip("PLAYCUE_TEST_RUNNER_WORKER is not set; skipping compatibility test with ansible-runner worker")
	}
	e := startSessionWith(t, &executortest.Local{Command: argv, Dir: t.TempDir()}, handlerFunc(playbook), defaultTimeouts)
	const limit = time.Minute
	for name, want := range map[string]job.Status{"hello": job.Successful, "fail": job.Failed} {
		id := e.assignNamed(job.TypeJob, name)
		j := e.waitFor(id, limit, done)
		if j.Status != want || j.Cwd == "" || !strings.Contains(j.Args, name+".yml") || strings.Contains(string(j.Env), "hunter2") || j.Elapsed <= 0 {
			t.Errorf("%s: job = %+v", name, j)
		}
		events := e.events(id)
		if len(events) == 0 || events[0].Event != "playbook_on_start" || !slices.ContainsFunc(events, func(ev job.Event) bool { return ev.Event == "playbook_on_stats" }) {
			t.Errorf("%s: events = %+v", name, events)
		}
		var out strings.Builder
		must(t, job.ReadStdout(t.Context(), e.pool, j, func(s string) error { out.WriteString(s); return nil }))
		if !strings.Contains(out.String(), "PLAY RECAP") {
			t.Errorf("%s: output = %q", name, out.String())
		}
		if stat := map[string]string{"hello": `{"ok": 1}`, "fail": `{"failures": 1}`}[name]; string(j.HostStatusCounts) != stat {
			t.Errorf("%s: host status counts = %s, want %s", name, j.HostStatusCounts, stat)
		}
	}
	id := e.assignNamed(job.TypeJob, "slow")
	e.waitFor(id, limit, func(j job.Job) bool { return j.Cwd != "" })
	e.cancel(id)
	if j := e.waitFor(id, limit, done); j.Status != job.Canceled || j.Explanation != "" {
		t.Errorf("canceled job = %s, %q", j.Status, j.Explanation)
	}
	e.waitUnits(0, 0)
}
