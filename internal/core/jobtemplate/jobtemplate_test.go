package jobtemplate

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store/db"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

type env struct {
	*testing.T
	pool     *pgxpool.Pool
	svc      *Service
	projects *project.Service
	creds    *credential.Service
	org      int64
	project  int64
	inv      int64
}

func key(n byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{n}, 32)) }

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := migrated.NewPool(t)
	keys, err := secret.ParseKeys(key(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := secret.RegisterKeys(t.Context(), pool, keys); err != nil {
		t.Fatal(err)
	}
	st := settings.NewStore(settings.NewDefaultRegistry(), pool, keys, slog.New(slog.DiscardHandler))
	e := &env{T: t, pool: pool, svc: New(pool, keys, st), projects: project.New(pool), creds: credential.New(pool, keys)}
	e.org = e.value("INSERT INTO organizations (name) VALUES ('o') RETURNING id")
	e.inv = e.value("INSERT INTO inventories (name, organization_id) VALUES ('i', $1) RETURNING id", e.org)
	e.project = e.newProject("p", project.Project{})
	return e
}

func (e *env) must(err error) {
	e.Helper()
	if err != nil {
		e.Fatal(err)
	}
}

func (e *env) value(sql string, args ...any) (n int64) {
	e.Helper()
	e.must(e.pool.QueryRow(e.Context(), sql, args...).Scan(&n))
	return n
}

func (e *env) exec(sql string, args ...any) {
	e.Helper()
	_, err := e.pool.Exec(e.Context(), sql, args...)
	e.must(err)
}

func (e *env) tx(f func(ctx context.Context, tx pgx.Tx) error) error {
	return pgx.BeginFunc(e.Context(), e.pool, func(tx pgx.Tx) error { return f(e.Context(), tx) })
}

func (e *env) finish(id int64, status job.Status) {
	e.Helper()
	e.exec("UPDATE unified_jobs SET status = $2, finished = clock_timestamp(), worker_id = NULL WHERE id = $1", id, status)
}

// newProject 建立已經同步過、有 site.yml 的 project。
func (e *env) newProject(name string, p project.Project) int64 {
	e.Helper()
	p.Name, p.OrganizationID = name, e.org
	p.SCMType, p.SCMURL = "git", "https://example.com/a.git"
	e.must(e.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		p, err = e.projects.Create(ctx, tx, nil, p)
		return err
	}))
	e.finish(e.value("SELECT max(id) FROM project_updates"), job.Successful)
	e.exec("UPDATE projects SET scm_revision = 'abc', playbook_files = '{site.yml}' WHERE id = $1", p.ID)
	return p.ID
}

func (e *env) template(t Template) (out Template, err error) {
	if t.Name == "" {
		t.Name = "t"
	}
	if t.Options.JobType == "" {
		t.Options.JobType = TypeRun
	}
	if t.Playbook == "" {
		t.Playbook = "site.yml"
	}
	if t.ProjectID == nil {
		t.ProjectID = &e.project
	}
	if t.InventoryID == nil && !t.Ask.Inventory {
		t.InventoryID = &e.inv
	}
	err = e.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		out, err = e.svc.Create(ctx, tx, nil, t)
		return err
	})
	return out, err
}

func (e *env) newTemplate(t Template) Template {
	e.Helper()
	out, err := e.template(t)
	e.must(err)
	return out
}

func (e *env) update(id int64, ch Changes) error {
	return e.tx(func(ctx context.Context, tx pgx.Tx) error {
		cur, err := e.svc.Lock(ctx, tx, id, ch)
		if err == nil {
			_, err = e.svc.Update(ctx, tx, nil, cur, ch)
		}
		return err
	})
}

func (e *env) remove(id int64) error {
	return e.tx(func(ctx context.Context, tx pgx.Tx) error {
		cur, err := e.svc.Lock(ctx, tx, id, Changes{})
		if err == nil {
			err = e.svc.Delete(ctx, tx, nil, cur)
		}
		return err
	})
}

func (e *env) credential(namespace, name string, in credential.Inputs) int64 {
	e.Helper()
	typ := e.value("SELECT id FROM credential_types WHERE namespace = $1", namespace)
	c, err := e.creds.Create(e.Context(), nil, credential.Credential{Name: name, OrganizationID: &e.org, CredentialTypeID: typ}, in, 0)
	e.must(err)
	return c.ID
}

func (e *env) attach(template, id int64) error {
	return e.tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := e.svc.HoldCredentials(ctx, tx, "id", id); err != nil {
			return err
		}
		t, err := e.svc.Lock(ctx, tx, template, Changes{})
		if err != nil {
			return err
		}
		return e.svc.AddCredential(ctx, tx, nil, t, id)
	})
}

func (e *env) launch(template int64, p Prompts, passwords map[string]string) (j Job, ignored []string, err error) {
	err = e.tx(func(ctx context.Context, tx pgx.Tx) error {
		l, err := e.svc.PrepareLaunch(ctx, tx, template, p)
		if err != nil {
			return err
		}
		ignored = l.Ignored
		j, err = l.Run(ctx, nil, passwords)
		return err
	})
	return j, ignored, err
}

func (e *env) newJob(template int64, p Prompts) Job {
	e.Helper()
	j, _, err := e.launch(template, p, nil)
	e.must(err)
	return j
}

func (e *env) relaunch(id int64, failed bool) (j Job, unprompted bool, err error) {
	err = e.tx(func(ctx context.Context, tx pgx.Tx) error {
		old, err := e.svc.LockJob(ctx, tx, id)
		if err != nil {
			return err
		}
		l, err := e.svc.PrepareRelaunch(ctx, tx, old, failed)
		if err != nil {
			return err
		}
		unprompted = l.Unprompted
		j, err = l.Run(ctx, nil, nil)
		return err
	})
	return j, unprompted, err
}

// wantField 檢查 err 是 field 的錯誤，而且訊息包含 msg。
func (e *env) wantField(err error, field, msg string) {
	e.Helper()
	ve, ok := errors.AsType[*core.ValidationError](err)
	if !ok || !strings.Contains(strings.Join(ve.Fields[field], " "), msg) {
		e.Errorf("error = %v, want %s: %s", err, field, msg)
	}
}

func (e *env) dependencies(id int64) (ids []int64) {
	e.Helper()
	e.must(e.pool.QueryRow(e.Context(),
		"SELECT coalesce(array_agg(depends_on_id ORDER BY depends_on_id), '{}') FROM unified_job_dependencies WHERE job_id = $1", id).Scan(&ids))
	return ids
}

func TestValidation(t *testing.T) {
	e := newEnv(t)
	for name, c := range map[string]struct {
		t          Template
		field, msg string
	}{
		"playbook":       {Template{Options: Options{Playbook: "x.yml"}}, "playbook", "Playbook not found for project."},
		"branch":         {Template{Options: Options{SCMBranch: "dev"}}, "scm_branch", "does not allow overriding branch"},
		"ask branch":     {Template{Ask: Ask{SCMBranch: true}}, "ask_scm_branch_on_launch", "does not allow overriding branch"},
		"missing":        {Template{Options: Options{ProjectID: new(int64(9999))}}, "project", "Invalid pk"},
		"forks":          {Template{Options: Options{Forks: 201}}, "forks", "Maximum number of forks (200) exceeded."},
		"verbosity":      {Template{Options: Options{Verbosity: 6}}, "verbosity", "not a valid choice"},
		"job type":       {Template{Options: Options{JobType: "scan"}}, "job_type", "not a valid choice"},
		"variables":      {Template{Options: Options{ExtraVars: "- a"}}, "extra_vars", ""},
		"null character": {Template{Name: "a\x00"}, "name", "Null characters"},
	} {
		_, err := e.template(c.t)
		t.Run(name, func(t *testing.T) { (&env{T: t}).wantField(err, c.field, c.msg) })
	}
	a := e.newTemplate(Template{Name: "a"})
	if a.OrganizationID != e.org {
		t.Errorf("organization = %d", a.OrganizationID)
	}
	if _, err := e.template(Template{Name: "a"}); err == nil {
		t.Error("created a duplicate name")
	}
	if a.ID == e.project || e.value("SELECT count(*) FROM projects WHERE id = $1", a.ID) != 0 {
		t.Error("the id is also used by a project")
	}
	e.wantField(e.update(a.ID, Changes{Options: OptionChanges{InventoryID: new((*int64)(nil))}}), "inventory", "You must either set a default value")

	// 使用的物件被刪除、playbook 從 repo 移除之後，仍然可以修改其他欄位。
	e.exec("DELETE FROM inventories WHERE id = $1", e.inv)
	e.exec("UPDATE projects SET playbook_files = '{}'")
	e.must(e.update(a.ID, Changes{Description: new("d")}))
}

func TestHarmless(t *testing.T) {
	base := Template{ID: 1, Name: "t", Options: Options{Playbook: "a.yml", ProjectID: new(int64(1))}}
	for name, c := range map[string]struct {
		change func(*Template)
		want   bool
	}{
		"name":          {func(t *Template) { t.Name = "x" }, true},
		"limit":         {func(t *Template) { t.Options.Limit, t.Ask.Limit = "x", true }, true},
		"tags":          {func(t *Template) { t.Options.JobTags, t.Ask.Tags, t.Options.SkipTags = "x", true, "y" }, true},
		"same project":  {func(t *Template) { t.ProjectID = new(int64(1)) }, true},
		"extra vars":    {func(t *Template) { t.ExtraVars = "a: 1" }, false},
		"ask variables": {func(t *Template) { t.Ask.Variables = true }, false},
		"ask inventory": {func(t *Template) { t.Ask.Inventory = true }, false},
		"playbook":      {func(t *Template) { t.Playbook = "b.yml" }, false},
		"organization":  {func(t *Template) { t.OrganizationID = 2 }, false},
		"job type":      {func(t *Template) { t.Options.JobType = "check" }, false},
		"environment":   {func(t *Template) { t.EnvironmentID = new(int64(1)) }, false},
	} {
		next := base
		c.change(&next)
		if got := Harmless(base, next); got != c.want {
			t.Errorf("%s: Harmless = %v", name, got)
		}
	}
}

func TestLaunchPrompts(t *testing.T) {
	e := newEnv(t)
	tpl := e.newTemplate(Template{
		Options: Options{ExtraVars: "a: 1\nb: 2\n", Limit: "web", Forks: 3},
		Ask:     Ask{Variables: true, Limit: true},
	})
	j, ignored, err := e.launch(tpl.ID, Prompts{
		ExtraVars: map[string]any{"b": "{{ x }}", "n": json.Number("12345678901234567890")}, Limit: new("db"), Forks: new(int32(9)), Verbosity: new(int32(0)),
	}, nil)
	e.must(err)
	if !slices.Equal(ignored, []string{"forks"}) {
		t.Errorf("ignored = %v", ignored)
	}
	if j.Options.Limit != "db" || j.Options.Forks != 3 || j.Status != job.Pending || j.LaunchType != LaunchManual || *j.TemplateID != tpl.ID {
		t.Errorf("job = %+v", j)
	}
	if want := `{"a":1,"b":"{{ x }}","n":12345678901234567890}`; j.ExtraVars != want {
		t.Errorf("extra vars = %s", j.ExtraVars)
	}
	if want := (Prompts{ExtraVars: map[string]any{"b": "{{ x }}", "n": json.Number("12345678901234567890")}, Limit: new("db")}); !reflect.DeepEqual(j.Prompts, want) {
		t.Errorf("prompts = %+v", j.Prompts)
	}
	// 稽核紀錄不含變數的內容。
	if n := e.value("SELECT count(*) FROM activity_stream WHERE object_type = 'job' AND related_id = $1 AND changes::text NOT LIKE '%{{ x }}%' AND changes ? 'extra_vars'", tpl.ID); n != 1 {
		t.Errorf("%d activity entries", n)
	}
	// 之後修改 job template 不影響已經啟動的 job。
	e.must(e.update(tpl.ID, Changes{Options: OptionChanges{Limit: new("other")}}))
	got, err := e.svc.GetJob(t.Context(), j.ID)
	e.must(err)
	if got.Options.Limit != "db" {
		t.Errorf("limit = %q", got.Options.Limit)
	}
	_, _, err = e.launch(9999, Prompts{}, nil)
	if !errors.Is(err, core.ErrNotFound) {
		t.Errorf("launch a missing template = %v", err)
	}
}

func TestLaunchNeedsInventory(t *testing.T) {
	e := newEnv(t)
	tpl := e.newTemplate(Template{Ask: Ask{Inventory: true}})
	_, _, err := e.launch(tpl.ID, Prompts{}, nil)
	e.wantField(err, "resources_needed_to_start", "inventory is missing")
	j := e.newJob(tpl.ID, Prompts{InventoryID: &e.inv})
	if *j.InventoryID != e.inv {
		t.Errorf("inventory = %v", j.InventoryID)
	}
	e.exec("INSERT INTO hosts (name, inventory_id) VALUES ('a', $1), ('b', $1)", e.inv)
	e.exec("UPDATE organizations SET max_hosts = 2")
	e.newJob(tpl.ID, Prompts{InventoryID: &e.inv})
	e.exec("UPDATE organizations SET max_hosts = 1")
	_, _, err = e.launch(tpl.ID, Prompts{InventoryID: &e.inv}, nil)
	if _, ok := errors.AsType[*inventory.HostLimitError](err); !ok {
		t.Errorf("launch over max_hosts = %v", err)
	}
}

func TestLaunchProjectState(t *testing.T) {
	e := newEnv(t)
	tpl := e.newTemplate(Template{})
	last := e.value("SELECT max(id) FROM project_updates")
	if d := e.dependencies(e.newJob(tpl.ID, Prompts{}).ID); len(d) != 0 {
		t.Errorf("dependencies = %v", d)
	}
	e.finish(last, job.Failed)
	_, _, err := e.launch(tpl.ID, Prompts{}, nil)
	e.wantField(err, "playbook", missingRevision)

	// 從來沒有成功過：等待進行中的 update，沒有時不能啟動。
	e.exec("UPDATE projects SET scm_revision = ''")
	e.exec("UPDATE unified_jobs SET status = 'pending', finished = NULL WHERE id = $1", last)
	if d := e.dependencies(e.newJob(tpl.ID, Prompts{}).ID); !slices.Equal(d, []int64{last}) {
		t.Errorf("dependencies = %v", d)
	}
	e.finish(last, job.Canceled)
	_, _, err = e.launch(tpl.ID, Prompts{}, nil)
	e.wantField(err, "playbook", missingRevision)

	e.exec("UPDATE projects SET scm_update_on_launch = true")
	if d := e.dependencies(e.newJob(tpl.ID, Prompts{}).ID); len(d) != 1 || d[0] <= last {
		t.Errorf("dependencies with scm_update_on_launch = %v", d)
	}
}

func TestLaunchBranch(t *testing.T) {
	e := newEnv(t)
	p := e.newProject("branches", project.Project{AllowOverride: true, Settings: project.Settings{SCMBranch: "main", SCMDeleteOnUpdate: true}})
	tpl := e.newTemplate(Template{Options: Options{ProjectID: &p, Playbook: "other.yml"}, Ask: Ask{SCMBranch: true}})
	if j := e.newJob(tpl.ID, Prompts{SCMBranch: new("main")}); j.ProjectSync || len(e.dependencies(j.ID)) != 0 {
		t.Errorf("job on the default branch = %+v", j)
	}
	j := e.newJob(tpl.ID, Prompts{SCMBranch: new("dev")})
	if !j.ProjectSync || j.ProjectUpdateID == nil || !slices.Equal(e.dependencies(j.ID), []int64{*j.ProjectUpdateID}) {
		t.Fatalf("job = %+v", j)
	}
	uj, err := job.Get(t.Context(), e.pool, *j.ProjectUpdateID)
	e.must(err)
	u, err := e.projects.UpdateOf(t.Context(), uj)
	e.must(err)
	if u.SCMBranch != "dev" || !u.Sync || u.SCMDeleteOnUpdate || u.LaunchType != project.LaunchSync {
		t.Errorf("update = %+v", u)
	}
	// 不影響 project 的內容與狀態。
	e.must(e.tx(func(ctx context.Context, tx pgx.Tx) error {
		return project.SaveResult(ctx, tx, u, project.Result{Revision: "def", Requirements: "r", Playbooks: []string{"other.yml"}})
	}))
	e.finish(u.ID, job.Failed)
	got, err := e.projects.ByID(t.Context(), []int64{p})
	e.must(err)
	if got[p].SCMRevision != "abc" || *got[p].LastUpdateID == u.ID {
		t.Errorf("project = %+v", got[p])
	}
	if u, err = e.projects.UpdateOf(t.Context(), uj); err != nil || u.SCMRevision != "def" || u.Requirements != "r" {
		t.Errorf("update = %+v, %v", u, err)
	}
	e.newJob(tpl.ID, Prompts{SCMBranch: new("dev")})

	err = e.tx(func(ctx context.Context, tx pgx.Tx) error {
		ch := project.Changes{AllowOverride: new(false)}
		cur, err := e.projects.Lock(ctx, tx, p, ch)
		if err == nil {
			_, err = e.projects.Update(ctx, tx, nil, cur, ch, nil)
		}
		return err
	})
	e.wantField(err, "allow_override", "One or more job templates depend on branch override")
}

func TestCredentials(t *testing.T) {
	e := newEnv(t)
	tpl := e.newTemplate(Template{Ask: Ask{Credential: true}})
	machine := e.credential("ssh", "m1", credential.Inputs{"username": "u", "password": "ASK"})
	other := e.credential("ssh", "m2", credential.Inputs{"username": "v"})
	vault := e.credential("vault", "v1", credential.Inputs{"vault_password": "ASK", "vault_id": "prod"})
	scm := e.credential("scm", "s", credential.Inputs{})
	e.must(e.attach(tpl.ID, machine))
	e.must(e.attach(tpl.ID, machine)) // 已經加入
	for id, msg := range map[int64]string{other: "Cannot assign multiple Machine credentials.", scm: "Cannot assign a Credential of kind `scm`."} {
		if err := e.attach(tpl.ID, id); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("attach = %v, want %s", err, msg)
		}
	}
	e.must(e.attach(tpl.ID, vault))

	_, _, err := e.launch(tpl.ID, Prompts{}, map[string]string{"ssh_password": ""})
	e.wantField(err, "passwords_needed_to_start", "ssh_password vault_password.prod")
	_, _, err = e.launch(tpl.ID, Prompts{Credentials: []int64{machine}}, map[string]string{"ssh_password": "x", "vault_password.prod": "y"})
	e.wantField(err, "credentials", "Removing Vault (id=prod) credential at launch time without replacement")
	_, _, err = e.launch(tpl.ID, Prompts{Credentials: []int64{other, vault, scm}}, map[string]string{"vault_password.prod": "y"})
	e.wantField(err, "credentials", "Cannot assign a Credential of kind `scm`")

	j, _, err := e.launch(tpl.ID, Prompts{Credentials: []int64{other, vault}}, map[string]string{"vault_password.prod": "secret-y", "unused": "z"})
	e.must(err)
	if !slices.Equal(j.Credentials, []int64{other, vault}) || !slices.Equal(j.Prompts.Credentials, []int64{other}) {
		t.Errorf("credentials = %v, prompted %v", j.Credentials, j.Prompts.Credentials)
	}
	if n := e.value("SELECT count(*) FROM job_passwords WHERE data LIKE '%secret-y%'"); n != 0 {
		t.Error("the password is not encrypted")
	}
	prompts, err := e.svc.CredentialPrompts(t.Context(), j)
	e.must(err)
	if want := map[int64]map[string]string{vault: {"vault_password": "secret-y"}}; !reflect.DeepEqual(prompts, want) {
		t.Errorf("prompts = %v", prompts)
	}

	// 使用中的 credential 與 inventory 不能刪除。
	var active *core.ActiveJobsError
	err = e.tx(func(ctx context.Context, tx pgx.Tx) error {
		c, err := e.creds.Lock(ctx, tx, vault, credential.Changes{})
		if err != nil {
			return err
		}
		return e.creds.Delete(ctx, tx, nil, c)
	})
	if !errors.As(err, &active) || active.Jobs[0] != (core.ActiveJob{ID: j.ID, Type: "job"}) {
		t.Errorf("delete a credential in use = %v", err)
	}

	// 換金鑰之後仍然可以解密；取消時刪除密碼。
	keys, err := secret.ParseKeys(key(2) + "," + key(1))
	e.must(err)
	rotated := New(e.pool, keys, e.svc.settings)
	_, err = secret.Rotate(t.Context(), e.pool, keys, func(ctx context.Context, tx pgx.Tx) error {
		n, err := rotated.Reencrypt(ctx, tx)
		if n != 1 {
			t.Errorf("re-encrypted %d", n)
		}
		return errors.Join(err, func() error { _, err := credential.New(e.pool, keys).Reencrypt(ctx, tx); return err }())
	})
	e.must(err)
	if got, err := rotated.CredentialPrompts(t.Context(), j); err != nil || !reflect.DeepEqual(got, prompts) {
		t.Errorf("prompts after rotation = %v, %v", got, err)
	}
	e.must(e.tx(func(ctx context.Context, tx pgx.Tx) error {
		cur, err := rotated.LockJob(ctx, tx, j.ID)
		if err != nil {
			return err
		}
		return rotated.CancelJob(ctx, tx, nil, cur)
	}))
	if n := e.value("SELECT count(*) FROM job_passwords"); n != 0 {
		t.Error("the passwords are kept after canceling the job")
	}
}

func TestRelaunch(t *testing.T) {
	e := newEnv(t)
	tpl := e.newTemplate(Template{Options: Options{ExtraVars: "a: 1"}, Ask: Ask{Variables: true}})
	first := e.newJob(tpl.ID, Prompts{ExtraVars: map[string]any{"b": "x"}})
	_, _, err := e.relaunch(first.ID, true)
	e.wantField(err, "hosts", "Wait until job finishes")
	e.finish(first.ID, job.Failed)
	_, _, err = e.relaunch(first.ID, true)
	e.wantField(err, "hosts", "playbook stats not available")
	e.exec("INSERT INTO job_host_summaries (job_id, host_name, changed, dark, failures, ignored, ok, processed, rescued, skipped) VALUES "+
		"($1, 'ok', 0,0,0,0,1,1,0,0), ($1, 'bad', 0,0,1,0,1,1,0,0), ($1, 'gone', 0,1,0,0,0,1,0,0)", first.ID)

	// 使用目前的 job template，加上原本提供的值。
	e.must(e.update(tpl.ID, Changes{Options: OptionChanges{ExtraVars: new("a: 2")}}))
	j, unprompted, err := e.relaunch(first.ID, true)
	e.must(err)
	if j.ExtraVars != `{"a":2,"b":"x"}` || j.Options.Limit != "bad,gone" || j.Prompts.Limit != nil || j.LaunchType != LaunchRelaunch || unprompted {
		t.Errorf("job = %+v, unprompted %v", j, unprompted)
	}
	e.finish(j.ID, job.Successful)

	// 失敗的 host 可能已經被之後修改的 limit 排除。
	e.must(e.update(tpl.ID, Changes{Options: OptionChanges{Limit: new("web")}}))
	if j, unprompted, err = e.relaunch(first.ID, true); err != nil || !unprompted {
		t.Errorf("relaunch outside the current limit = %+v, %v, %v", j, unprompted, err)
	}
	e.finish(j.ID, job.Successful)
	e.must(e.update(tpl.ID, Changes{Options: OptionChanges{Limit: new("")}}))
	e.exec("UPDATE job_host_summaries SET host_name = 'all' WHERE host_name = 'bad'")
	_, _, err = e.relaunch(first.ID, true)
	e.wantField(err, "hosts", `"all" would be interpreted as a pattern`)
	e.exec("UPDATE job_host_summaries SET host_name = 'dbs' WHERE host_name = 'all'")
	e.exec("INSERT INTO groups (inventory_id, name) VALUES ($1, 'dbs')", e.inv)
	_, _, err = e.relaunch(first.ID, true)
	e.wantField(err, "hosts", `"dbs" would be interpreted as a pattern`)

	e.must(e.update(tpl.ID, Changes{Ask: AskChanges{Variables: new(false)}}))
	if j, unprompted, err = e.relaunch(first.ID, false); err != nil || !unprompted || j.ExtraVars != `{"a":2,"b":"x"}` {
		t.Errorf("relaunch without the prompt = %+v, %v, %v", j, unprompted, err)
	}

	var active *core.ActiveJobsError
	if err := e.remove(tpl.ID); !errors.As(err, &active) {
		t.Errorf("delete a template in use = %v", err)
	}
	e.finish(j.ID, job.Successful)
	e.must(e.remove(tpl.ID))
	if j, _, err = e.relaunch(first.ID, false); err != nil || j.TemplateID != nil || j.ExtraVars != `{"a":1,"b":"x"}` {
		t.Errorf("relaunch without the template = %+v, %v", j, err)
	}
}

func TestIsPattern(t *testing.T) {
	for name, want := range map[string]bool{
		"web1.example.com": false, "fe80::1": false, "10.0.0.1": false, "a_b-c": false, "all": true, "a,b": true, "web*": true,
		"!web": true, "&web": true, "~web": true, "@file": true, "a:b": true, "web[0]": true, " a": true, "a b": true, "a\tb": true, "": true,
	} {
		if got := isPattern(name); got != want {
			t.Errorf("isPattern(%q) = %v", name, got)
		}
	}
}

func TestBlockedByTemplate(t *testing.T) {
	e := newEnv(t)
	tpl := e.newTemplate(Template{})
	a, b := e.newJob(tpl.ID, Prompts{}), e.newJob(tpl.ID, Prompts{})
	pending := func() (ids []int64) {
		e.must(e.tx(func(ctx context.Context, tx pgx.Tx) error {
			jobs, err := job.LockPending(ctx, tx, 10)
			for _, j := range jobs {
				ids = append(ids, j.ID)
			}
			blocked, err2 := db.New(tx).ListBlockedJobs(ctx)
			if len(jobs)+len(blocked) != 2 {
				t.Errorf("%d pending and %d blocked", len(jobs), len(blocked))
			}
			return errors.Join(err, err2)
		}))
		return ids
	}
	if got := pending(); !slices.Equal(got, []int64{a.ID}) {
		t.Errorf("pending = %v, want %d", got, a.ID)
	}
	e.finish(a.ID, job.Successful)
	e.must(e.update(tpl.ID, Changes{Options: OptionChanges{AllowSimultaneous: new(true)}}))
	c := e.newJob(tpl.ID, Prompts{})
	if got := pending(); !slices.Equal(got, []int64{b.ID, c.ID}) {
		t.Errorf("pending with allow_simultaneous = %v", got)
	}
}

func TestDeleteOrganization(t *testing.T) {
	e := newEnv(t)
	tpl := e.newTemplate(Template{})
	j := e.newJob(tpl.ID, Prompts{})
	ids := identity.New(e.pool, password.New(password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}, 0), nil)
	var active *core.ActiveJobsError
	if err := ids.DeleteOrganization(t.Context(), nil, e.org); !errors.As(err, &active) {
		t.Fatalf("delete an organization in use = %v", err)
	}
	e.finish(j.ID, job.Successful)
	e.must(ids.DeleteOrganization(t.Context(), nil, e.org))
	if n := e.value("SELECT count(*) FROM activity_stream WHERE object_type = 'job_template' AND operation = 'delete' AND object_id = $1", tpl.ID); n != 1 {
		t.Errorf("%d delete entries", n)
	}
	if got, err := e.svc.GetJob(t.Context(), j.ID); err != nil || got.TemplateID != nil || got.OrganizationID != nil {
		t.Errorf("job = %+v, %v", got, err)
	}
}

func TestSchemas(t *testing.T) {
	e := newEnv(t)
	tpl := e.newTemplate(Template{})
	j := e.newJob(tpl.ID, Prompts{})
	for _, s := range []*query.Schema{Schema, JobSchema} {
		e.must(s.Check())
	}
	q := query.New(Schema)
	q.And(Schema.Eq("status", "pending"))
	items, err := e.svc.List(t.Context(), q, 10, 0)
	if err != nil || len(items) != 1 || *items[0].CurrentJobID != j.ID || items[0].LastJobID != nil {
		t.Errorf("templates = %+v, %v", items, err)
	}
	recent, err := e.svc.RecentJobs(t.Context(), []int64{tpl.ID})
	if err != nil || len(recent[tpl.ID]) != 1 || recent[tpl.ID][0].ID != j.ID {
		t.Errorf("recent jobs = %+v, %v", recent, err)
	}
}
