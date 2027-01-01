package jobrun

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/executor/executortest"
	"github.com/elleryq/playcue/internal/jobcontrol"
	"github.com/elleryq/playcue/internal/runner"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/snapshot"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

const playbook = `- hosts: all
  gather_facts: false
  tasks:
    - ansible.builtin.debug:
        msg: "<{{ inventory_hostname }}|{{ color }}|{{ greeting }}|{{ prompted }}|{{ big }}|{{ awx_job_id }}|{{ tower_inventory_name }}>"
    - ansible.builtin.set_stats:
        data: {result: "{{ color }}"}
`

type env struct {
	*testing.T
	pool    *pgxpool.Pool
	keys    *secret.Keyring
	h       *Handler
	snaps   snapshot.Store
	org     int64
	inv     int64
	project project.Project
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := migrated.NewPool(t)
	keys, err := secret.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	must(t, err)
	must(t, secret.RegisterKeys(t.Context(), pool, keys))
	st := settings.NewStore(settings.NewDefaultRegistry(), pool, keys, slog.New(slog.DiscardHandler))
	creds, snaps := credential.New(pool, keys), snapshot.NewPostgres(pool)
	cache, err := snapshot.NewCache(snaps, t.TempDir(), 0)
	must(t, err)
	t.Cleanup(func() { _ = cache.Close() })
	e := &env{T: t, pool: pool, keys: keys, snaps: snaps, h: &Handler{
		Jobs: jobtemplate.New(pool, keys, st), Projects: project.New(pool), Inventories: inventory.New(pool), Credentials: creds,
		Environments: executionenv.New(pool, creds, st), Settings: st, Cache: cache,
	}}
	must(t, pool.QueryRow(t.Context(), "INSERT INTO organizations (name) VALUES ('o') RETURNING id").Scan(&e.org))
	e.tx(func(ctx context.Context, tx pgx.Tx) error {
		i, err := e.h.Inventories.Create(ctx, tx, nil, inventory.Inventory{Name: "庫存", OrganizationID: e.org, Variables: "color: 藍\U0001F600"})
		if err != nil {
			return err
		}
		e.inv = i.ID
		ed, err := e.h.Inventories.Edit(ctx, tx, nil, i.ID)
		if err != nil {
			return err
		}
		for _, h := range []inventory.Host{
			{Name: "web", Enabled: true, Variables: "ansible_connection: local\nansible_python_interpreter: auto_silent"}, {Name: "off"},
		} {
			if _, err := ed.CreateHost(ctx, h); err != nil {
				return err
			}
		}
		e.project, err = e.h.Projects.Create(ctx, tx, nil, project.Project{
			Name: "p", OrganizationID: e.org, Settings: project.Settings{SCMType: "git", SCMURL: "https://example.com/a.git", SCMBranch: "main"},
			AllowOverride: true,
		})
		return err
	})
	e.exec("UPDATE unified_jobs SET status = 'successful', finished = now()")
	e.exec("UPDATE projects SET scm_revision = 'abc', playbook_files = '{site.yml}'")
	e.snapshot("abc", fstest.MapFS{
		"project/site.yml":                    {Data: []byte(playbook), Mode: 0o644},
		"project/ansible.cfg":                 {Data: []byte("[ssh_connection]\nroles_path = no\n[defaults]\n# x\nroles_path = roles:other ; comment\ncollections_paths: cols\n"), Mode: 0o644},
		"requirements_roles/r/tasks/main.yml": {Data: []byte("[]"), Mode: 0o644},
	})
	return e
}

func (e *env) snapshot(revision string, content fs.FS) {
	e.Helper()
	must(e.T, e.snaps.Put(e.Context(), snapshot.Key{ProjectID: e.project.ID, Revision: revision}, content))
}

func (e *env) tx(f func(ctx context.Context, tx pgx.Tx) error) {
	e.Helper()
	must(e.T, pgx.BeginFunc(e.Context(), e.pool, func(tx pgx.Tx) error { return f(e.Context(), tx) }))
}

func (e *env) exec(sql string, args ...any) {
	e.Helper()
	_, err := e.pool.Exec(e.Context(), sql, args...)
	must(e.T, err)
}

func (e *env) set(key string, v any) {
	e.Helper()
	b, err := json.Marshal(v)
	must(e.T, err)
	must(e.T, e.h.Settings.Set(e.Context(), map[string]json.RawMessage{key: b}))
}

func (e *env) credential(namespace string, in credential.Inputs) int64 {
	e.Helper()
	var typ int64
	must(e.T, e.pool.QueryRow(e.Context(), "SELECT id FROM credential_types WHERE namespace = $1", namespace).Scan(&typ))
	c, err := e.h.Credentials.Create(e.Context(), nil, credential.Credential{Name: namespace + strconv.Itoa(int(e.count("credentials"))), OrganizationID: &e.org, CredentialTypeID: typ}, in, 0)
	must(e.T, err)
	return c.ID
}

// launch 建立 job template 並啟動。
func (e *env) launch(t jobtemplate.Template, p jobtemplate.Prompts, passwords map[string]string, creds ...int64) (j jobtemplate.Job) {
	e.Helper()
	t.Name = "t" + strconv.Itoa(len(e.Name())+int(e.count("job_templates")))
	t.Options.JobType, t.InventoryID, t.ProjectID = jobtemplate.TypeRun, &e.inv, &e.project.ID
	if t.Playbook == "" {
		t.Playbook = "site.yml"
	}
	e.tx(func(ctx context.Context, tx pgx.Tx) error {
		t, err := e.h.Jobs.Create(ctx, tx, nil, t)
		if err != nil {
			return err
		}
		for _, id := range creds {
			if err := e.h.Jobs.AddCredential(ctx, tx, nil, t, id); err != nil {
				return err
			}
		}
		l, err := e.h.Jobs.PrepareLaunch(ctx, tx, t.ID, p)
		if err != nil {
			return err
		}
		j, err = l.Run(ctx, nil, passwords)
		return err
	})
	return j
}

func (e *env) count(table string) (n int64) {
	e.Helper()
	must(e.T, e.pool.QueryRow(e.Context(), "SELECT count(*) FROM "+table).Scan(&n))
	return n
}

func (e *env) prepare(j jobtemplate.Job) *jobcontrol.Prepared {
	e.Helper()
	p, err := e.h.Prepare(e.Context(), j.Job, func(string) {})
	must(e.T, err)
	e.Cleanup(func() { _ = p.Close() })
	return p
}

func (e *env) file(p *jobcontrol.Prepared, name string) string {
	e.Helper()
	b, err := fs.ReadFile(p.Job.PrivateDataDir, name)
	must(e.T, err)
	return string(b)
}

func (e *env) wantFailure(j jobtemplate.Job, msg string) {
	e.Helper()
	_, err := e.h.Prepare(e.Context(), j.Job, func(string) {})
	if f, ok := errors.AsType[*jobcontrol.Failure](err); !ok || !strings.Contains(f.Explanation, msg) {
		e.Errorf("error = %v, want %q", err, msg)
	}
}

func TestPrepare(t *testing.T) {
	e := newEnv(t)
	machine := e.credential("ssh", credential.Inputs{"username": "deploy", "become_method": "sudo", "become_password": "ASK"})
	vault := e.credential("vault", credential.Inputs{"vault_password": "v4ult", "vault_id": "prod"})
	e.set(settings.MaxForks, 5)
	e.set(settings.DefaultJobTimeout, 60)
	e.set(settings.TaskEnv, map[string]string{"HTTP_PROXY": "http://proxy", "JOB_ID": "0", "ANSIBLE_FORCE_COLOR": "False"})
	j := e.launch(jobtemplate.Template{Options: jobtemplate.Options{
		Forks: 5, Limit: "it's; -x", Verbosity: 2, JobTags: "a", SkipTags: "b", StartAtTask: "--check", BecomeEnabled: true, DiffMode: true, ForceHandlers: true,
	}}, jobtemplate.Prompts{}, map[string]string{"become_password": "b3come"}, machine, vault)
	e.set(settings.MaxForks, 3)

	p := e.prepare(j)
	must(t, fstest.TestFS(p.Job.PrivateDataDir, "project/site.yml", "inventory/hosts", "env/extravars", "env/cmdline", "requirements_roles/r/tasks/main.yml"))
	must(t, runner.Transmit(io.Discard, p.Job))
	want := `'--user=deploy' '--become-method=sudo' '--ask-become-pass' '--vault-id=prod@prompt' '--become' '--diff' '--forks=3' '--force-handlers' ` +
		`'--limit=it'"'"'s; -x' '-vv' '--tags=a' '--skip-tags=b' '--start-at-task=--check'`
	if got := e.file(p, "env/cmdline"); got != want {
		t.Errorf("cmdline = %s\nwant      %s", got, want)
	}
	if info, err := fs.Stat(p.Job.PrivateDataDir, "inventory/hosts"); err != nil || info.Mode() != 0o700 {
		t.Errorf("inventory script = %v, %v", info, err)
	}
	if info, err := fs.Stat(p.Job.PrivateDataDir, "cp"); err != nil || !info.IsDir() {
		t.Errorf("cp = %v, %v", info, err)
	}
	if len(p.Hosts) != 1 || p.Hosts["web"] == 0 {
		t.Errorf("hosts = %v", p.Hosts)
	}
	for _, s := range []string{"b3come", "v4ult"} {
		if !slices.Contains(p.Secrets, s) {
			t.Errorf("%s is not masked", s)
		}
	}
	environment := p.Job.Kwargs["envvars"].(map[string]string)
	for name, want := range map[string]string{
		"JOB_ID": strconv.FormatInt(j.ID, 10), "HTTP_PROXY": "http://proxy", "ANSIBLE_FORCE_COLOR": "False", "PROJECT_REVISION": "abc",
		"ANSIBLE_ROLES_PATH":       "/runner/requirements_roles:roles:other:~/.ansible/roles:/usr/share/ansible/roles:/etc/ansible/roles",
		"ANSIBLE_COLLECTIONS_PATH": "/runner/requirements_collections:cols:~/.ansible/collections:/usr/share/ansible/collections",
	} {
		if environment[name] != want {
			t.Errorf("%s = %q, want %q", name, environment[name], want)
		}
	}
	if s, _ := p.Job.Kwargs["settings"].(map[string]any); s["job_timeout"] != int64(60) || p.Job.Kwargs["container_image"] == nil || p.ExecutionEnvironmentID == nil {
		t.Errorf("kwargs = %v", p.Job.Kwargs["settings"])
	}
	if got, err := e.h.Jobs.GetJob(t.Context(), j.ID); err != nil || got.SCMRevision != "abc" {
		t.Errorf("revision = %q, %v", got.SCMRevision, err)
	}

	j = e.launch(jobtemplate.Template{Options: jobtemplate.Options{Playbook: "-x.yml", Timeout: -1}}, jobtemplate.Prompts{}, nil)
	p = e.prepare(j)
	if got := e.file(p, "env/cmdline"); got != "'--user=root'" || p.Job.Kwargs["settings"] != nil || p.Job.Kwargs["playbook"] != "./-x.yml" {
		t.Errorf("cmdline = %s, kwargs = %v", got, p.Job.Kwargs["playbook"])
	}
}

func TestExtraVars(t *testing.T) {
	e := newEnv(t)
	j := e.launch(jobtemplate.Template{
		Options: jobtemplate.Options{ExtraVars: `{"a": "{{ x }}", "b": "old", "awx_job_id": "{{ y }}"}`}, Ask: jobtemplate.Ask{Variables: true},
	}, jobtemplate.Prompts{ExtraVars: map[string]any{"b": "{{ z }}", "c": map[string]any{"k\n": []any{"é", nil, true, json.Number("1e5")}}}}, nil)
	get := func(mode string) string {
		e.set(settings.AllowJinjaInExtraVars, mode)
		return e.file(e.prepare(j), "env/extravars")
	}
	id := strconv.FormatInt(j.ID, 10)
	for mode, want := range map[string][]string{
		"template": {`? "a" : "{{ x }}"`, `? !unsafe "b" : !unsafe "{{ z }}"`, `? !unsafe "c" : {? !unsafe "k\U0000000a" : [!unsafe "\U000000e9", null, true, 1.0e+5]}`,
			`? !unsafe "awx_job_id" : ` + id, `? !unsafe "tower_inventory_name" : !unsafe "\U`},
		"never":  {`? !unsafe "a" : !unsafe "{{ x }}"`, `? !unsafe "b" : !unsafe "{{ z }}"`},
		"always": {`? "a" : "{{ x }}"`, `? "b" : "{{ z }}"`},
	} {
		got := get(mode)
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: extra vars do not contain %s:\n%s", mode, w, got)
			}
		}
	}
}

// 等待期間使用的物件被刪除，或 project 同步失敗。
func TestFailures(t *testing.T) {
	e := newEnv(t)
	for i, field := range []string{"username", "become_method", "become_username"} {
		v := []string{"{{ lookup('pipe', 'id') }}", "{{ {'a': 1}['a'] }}", "{% set a = '%' %}x"}[i]
		c := e.credential("ssh", credential.Inputs{field: v})
		e.wantFailure(e.launch(jobtemplate.Template{}, jobtemplate.Prompts{}, nil, c), "Inline Jinja")
	}

	j := e.launch(jobtemplate.Template{}, jobtemplate.Prompts{}, nil)
	e.exec("UPDATE jobs SET credential_count = 1 WHERE id = $1", j.ID)
	e.wantFailure(j, "credential used by this job has been deleted")

	branch := e.launch(jobtemplate.Template{Options: jobtemplate.Options{SCMBranch: "dev"}}, jobtemplate.Prompts{}, nil)
	e.wantFailure(branch, "Missing a revision")
	e.exec("UPDATE project_updates SET scm_revision = 'def' WHERE id = $1", *branch.ProjectUpdateID)
	e.wantFailure(branch, "no longer available")
	e.snapshot("def", fstest.MapFS{"project/dev.yml": {Data: []byte("[]")}})
	if p := e.prepare(branch); e.file(p, "project/dev.yml") != "[]" {
		t.Error("the content of the branch was not used")
	}
	e.exec("UPDATE jobs SET project_update_id = NULL WHERE id = $1", branch.ID)
	e.wantFailure(branch, "no longer exists")

	j = e.launch(jobtemplate.Template{}, jobtemplate.Prompts{}, nil)
	e.exec("UPDATE unified_jobs SET status = 'failed', finished = now() WHERE type = 'project_update'")
	e.wantFailure(j, "failed to synchronize")
	e.exec("UPDATE projects SET scm_update_on_launch = true")
	e.prepare(j)
	e.exec("UPDATE jobs SET project_id = NULL WHERE id = $1", j.ID)
	e.wantFailure(j, explainProject)
	e.exec("UPDATE jobs SET inventory_id = NULL WHERE id = $1", j.ID)
	e.wantFailure(j, explainInventory)
}

// compat 以實際的 worker 執行 p，不使用容器。回傳狀態、輸出與事件的名稱。
func (e *env) compat(argv []string, p *jobcontrol.Prepared, seen ...func(runner.Event)) (status, stdout string, events []string) {
	e.Helper()
	for name := range p.Job.Kwargs {
		if strings.HasPrefix(name, "process_isolation") || strings.HasPrefix(name, "container_") {
			delete(p.Job.Kwargs, name)
		}
	}
	id, err := strconv.ParseInt(p.Job.Kwargs["ident"].(string), 10, 64)
	must(e.T, err)
	work, err := (&executortest.Local{Command: argv, Dir: e.TempDir()}).Submit(e.Context(), executor.NewID(id), p.Job)
	must(e.T, err)
	defer func() { _ = work.Release(context.WithoutCancel(e.Context())) }()
	stream, err := work.Results(e.Context())
	must(e.T, err)
	defer func() { _ = stream.Close() }()
	var out strings.Builder
	res, err := runner.Process(stream, runner.Handler{Event: func(ev runner.Event) error {
		out.WriteString(ev.Stdout)
		events = append(events, ev.Event)
		for _, f := range seen {
			f(ev)
		}
		return nil
	}})
	must(e.T, err)
	return res.Status.Status, out.String(), events
}

// 以實際的 ansible-runner worker 執行，指令由 PLAYCUE_TEST_RUNNER_WORKER 指定，未設定時略過。
func TestCompatJob(t *testing.T) {
	argv := strings.Fields(os.Getenv("PLAYCUE_TEST_RUNNER_WORKER"))
	if len(argv) == 0 {
		t.Skip("PLAYCUE_TEST_RUNNER_WORKER is not set; skipping compatibility test with ansible-runner worker")
	}
	e := newEnv(t)
	vault := e.credential("vault", credential.Inputs{"vault_password": "ASK", "vault_id": "prod"})
	j := e.launch(jobtemplate.Template{
		Options: jobtemplate.Options{ExtraVars: "greeting: 'hi {{ inventory_hostname }}'"}, Ask: jobtemplate.Ask{Variables: true},
	}, jobtemplate.Prompts{ExtraVars: map[string]any{"prompted": "{{ greeting }}", "big": json.Number("1e5")}}, map[string]string{"vault_password.prod": "v4ult"}, vault)
	p := e.prepare(j)
	stats := ""
	status, out, _ := e.compat(argv, p, func(ev runner.Event) {
		if ev.Event == "playbook_on_stats" {
			stats = string(ev.Raw)
		}
	})
	want := "<web|藍\U0001F600|hi web|{{ greeting }}|100000.0|" + strconv.FormatInt(j.ID, 10) + "|庫存>"
	if status != "successful" || !strings.Contains(out, want) || strings.Contains(out, "off") {
		t.Errorf("status = %s, want output %s:\n%s", status, want, out)
	}
	if !strings.Contains(stats, `"artifact_data"`) || !strings.Contains(stats, `"result"`) {
		t.Errorf("stats = %s", stats)
	}
	if n := e.count("unified_jobs WHERE type = '" + string(job.TypeJob) + "'"); n != 1 {
		t.Errorf("jobs = %d", n)
	}
}
