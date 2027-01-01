package jobrun

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/jobcontrol"
	"github.com/elleryq/playcue/internal/settings"
)

func (e *env) adHoc() *AdHoc {
	return &AdHoc{Handler: e.h, Commands: adhoc.New(e.pool, e.keys, e.h.Settings)}
}

// command 建立並啟動 ad hoc command。
func (e *env) command(o adhoc.Options, passwords map[string]string) (c adhoc.Command) {
	e.Helper()
	o.JobType, o.InventoryID = adhoc.TypeRun, &e.inv
	s := e.adHoc().Commands
	must(e.T, s.Check(e.Context(), o))
	e.tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := s.Hold(ctx, tx, o); err != nil {
			return err
		}
		var err error
		c, err = s.Run(ctx, tx, nil, o, passwords)
		return err
	})
	return c
}

func (e *env) prepareCommand(c adhoc.Command) *jobcontrol.Prepared {
	e.Helper()
	p, err := e.adHoc().Prepare(e.Context(), c.Job, func(string) {})
	must(e.T, err)
	return p
}

func TestPrepareAdHoc(t *testing.T) {
	e := newEnv(t)
	machine := e.credential("ssh", credential.Inputs{"username": "deploy", "become_password": "ASK"})
	e.set(settings.DefaultJobTimeout, 60)
	o := adhoc.Options{
		CredentialID: &machine, ModuleName: "command", ModuleArgs: "-x 'it'", Limit: "web", Forks: 4, Verbosity: 1, BecomeEnabled: true, DiffMode: true,
		ExtraVars: `{"a": "{{ x }}", "awx_job_id": "y"}`,
	}
	c := e.command(o, map[string]string{"become_password": "b3come"})
	e.set(settings.MaxForks, 2)
	p := e.prepareCommand(c)
	want := `'--user=deploy' '--ask-become-pass' '--become' '--diff' '--forks=2' '--limit=web' '-v' '--args=-x '"'"'it'"'"''`
	if got := e.file(p, "env/cmdline"); got != want {
		t.Errorf("cmdline = %s\nwant      %s", got, want)
	}
	vars := e.file(p, "env/extravars")
	for _, w := range []string{`? !unsafe "a" : !unsafe "{{ x }}"`, `? !unsafe "awx_job_id" : ` + strconv.FormatInt(c.ID, 10)} {
		if !strings.Contains(vars, w) {
			t.Errorf("extra vars do not contain %s:\n%s", w, vars)
		}
	}
	k := p.Job.Kwargs
	if k["module"] != "command" || k["host_pattern"] != "all" || k["playbook"] != nil || k["settings"].(map[string]any)["job_timeout"] != int64(60) {
		t.Errorf("kwargs = %v %v %v %v", k["module"], k["host_pattern"], k["playbook"], k["settings"])
	}
	if env := k["envvars"].(map[string]string); env["AD_HOC_COMMAND_ID"] != strconv.FormatInt(c.ID, 10) || env["ANSIBLE_LOAD_CALLBACK_PLUGINS"] != "1" {
		t.Errorf("AD_HOC_COMMAND_ID = %q", env["AD_HOC_COMMAND_ID"])
	}
	if !slices.Contains(p.Secrets, "b3come") || p.Hosts["web"] == 0 || p.ExecutionEnvironmentID == nil {
		t.Errorf("secrets or hosts are missing: %v", p.Hosts)
	}

	// 等待期間的變更。
	fails := func(msg string) {
		t.Helper()
		_, err := e.adHoc().Prepare(t.Context(), c.Job, func(string) {})
		if f, ok := errors.AsType[*jobcontrol.Failure](err); !ok || !strings.Contains(f.Explanation, msg) {
			t.Errorf("error = %v, want %q", err, msg)
		}
	}
	e.set(settings.AdHocCommands, []string{"ping"})
	fails("Unsupported module")
	e.set(settings.AdHocCommands, []string{"command"})
	e.exec("UPDATE ad_hoc_commands SET credential_id = NULL")
	fails("credential used by this job has been deleted")
	e.exec("UPDATE ad_hoc_commands SET inventory_id = NULL")
	fails(explainInventory)
}

func TestCompatAdHoc(t *testing.T) {
	argv := strings.Fields(os.Getenv("PLAYCUE_TEST_RUNNER_WORKER"))
	if len(argv) == 0 {
		t.Skip("PLAYCUE_TEST_RUNNER_WORKER is not set; skipping compatibility test with ansible-runner worker")
	}
	e := newEnv(t)
	e.tx(func(ctx context.Context, tx pgx.Tx) error {
		ed, err := e.h.Inventories.Edit(ctx, tx, nil, e.inv)
		if err != nil {
			return err
		}
		_, err = ed.CreateHost(ctx, inventory.Host{Name: "db", Enabled: true, Variables: "ansible_connection: local"})
		return err
	})
	for _, c := range []struct {
		name, status string
		o            adhoc.Options
		want, not    string
	}{
		{"command", "successful", adhoc.Options{ModuleName: "command", ModuleArgs: `echo "it's 藍" -v`, Limit: "web"}, "it's 藍 -v", "db |"},
		{"leading dash", "failed", adhoc.Options{ModuleName: "shell", ModuleArgs: "--version", Limit: "web"}, "web | FAILED", "ansible [core"},
		{"failure", "failed", adhoc.Options{ModuleName: "command", ModuleArgs: "false"}, "FAILED", "SUCCESS"},
		// 不在 inventory 中的 localhost 不會在執行環境中執行。
		{"localhost", "", adhoc.Options{ModuleName: "command", ModuleArgs: "echo reached", Limit: "localhost"}, "", "reached"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := *e
			e.T = t
			status, out, events := e.compat(argv, e.prepareCommand(e.command(c.o, nil)))
			if c.status != "" && status != c.status || !strings.Contains(out, c.want) || strings.Contains(out, c.not) {
				t.Errorf("status = %s, want %s and output %q without %q:\n%s", status, c.status, c.want, c.not, out)
			}
			if c.name == "command" && !slices.Contains(events, "runner_on_ok") {
				t.Errorf("events = %v", events)
			}
		})
	}
}
