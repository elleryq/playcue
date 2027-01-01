package project

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

type env struct {
	*testing.T
	pool *pgxpool.Pool
	svc  *Service
	org  int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := migrated.NewPool(t)
	e := &env{T: t, pool: pool, svc: New(pool)}
	e.org = e.value("INSERT INTO organizations (name) VALUES ('o') RETURNING id")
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

func gitSettings(url string) Settings { return Settings{SCMType: "git", SCMURL: url} }

func (e *env) create(p Project) (out Project, err error) {
	p.OrganizationID = e.org
	err = e.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		out, err = e.svc.Create(ctx, tx, nil, p)
		return err
	})
	return out, err
}

func (e *env) update(id int64, ch Changes) error {
	return e.tx(func(ctx context.Context, tx pgx.Tx) error {
		cur, err := e.svc.Lock(ctx, tx, id, ch)
		if err == nil {
			_, err = e.svc.Update(ctx, tx, nil, cur, ch, nil)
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

// updates 回傳 project 的 update，由舊到新。
func (e *env) updates(id int64) []Update {
	e.Helper()
	q := query.New(UpdateSchema)
	q.And(UpdateSchema.Eq("project", id))
	out, err := e.svc.ListUpdates(e.Context(), q, 100, 0)
	e.must(err)
	slices.SortFunc(out, func(a, b Update) int { return int(a.ID - b.ID) })
	return out
}

func (e *env) finish(id int64, status job.Status) {
	e.Helper()
	e.exec("UPDATE unified_jobs SET status = $2, finished = clock_timestamp() WHERE id = $1", id, status)
}

func (e *env) get(id int64) WithUpdates {
	e.Helper()
	found, err := e.svc.ByID(e.Context(), []int64{id})
	e.must(err)
	return found[id]
}

func TestProjectUpdates(t *testing.T) {
	e := newEnv(t)
	p, err := e.create(Project{Name: "p", Settings: gitSettings("https://example.com/a.git")})
	e.must(err)
	list := e.updates(p.ID)
	if len(list) != 1 || list[0].Status != job.Pending || list[0].LaunchType != LaunchManual || list[0].SCMURL != p.SCMURL || list[0].OrganizationID == nil {
		t.Fatalf("updates after create = %+v", list)
	}
	if got := e.get(p.ID); got.CurrentUpdateID == nil || *got.CurrentUpdateID != list[0].ID || got.LastUpdateID != nil {
		t.Errorf("project = %+v", got)
	}
	var active *core.ActiveJobsError
	if err := e.remove(p.ID); !errors.As(err, &active) || len(active.Jobs) != 1 || active.Jobs[0].ID != list[0].ID {
		t.Errorf("delete with an active update = %v", err)
	}
	e.must(e.update(p.ID, Changes{Description: new("d")}))
	if n := len(e.updates(p.ID)); n != 1 {
		t.Errorf("%d updates after changing the description", n)
	}
	e.must(e.update(p.ID, Changes{SCMBranch: new("dev")}))
	list = e.updates(p.ID)
	if len(list) != 2 || list[0].SCMBranch != "" || list[1].SCMBranch != "dev" {
		t.Errorf("updates after changing the branch = %+v", list)
	}
	e.finish(list[0].ID, job.Failed)
	e.finish(list[1].ID, job.Successful)
	e.must(e.tx(func(ctx context.Context, tx pgx.Tx) error {
		return SaveResult(ctx, tx, list[1], Result{Revision: "abc", Requirements: "r", Playbooks: []string{"b.yml", "a.yml"}})
	}))
	got := e.get(p.ID)
	if got.SCMRevision != "abc" || got.Requirements != "r" || got.CurrentUpdateID != nil || got.LastUpdateID == nil || *got.LastUpdateID != list[1].ID {
		t.Errorf("project after the update = %+v", got)
	}
	if books, err := e.svc.Playbooks(t.Context(), p.ID); err != nil || !slices.Equal(books, []string{"b.yml", "a.yml"}) {
		t.Errorf("playbooks = %v, %v", books, err)
	}

	// 清除舊的工作時保留最近一次的 update。
	e.exec("UPDATE unified_jobs SET created = now() - interval '9 days', finished = now() - interval '9 days'")
	cleanCtx, cancel := context.WithCancel(t.Context())
	c := &job.Cleaner{Conn: e.pool, Logger: slog.New(slog.DiscardHandler), Retention: func(context.Context) (int64, error) { return 1, nil }}
	done := make(chan struct{})
	go func() { c.Run(cleanCtx, time.Hour); close(done) }()
	for len(e.updates(p.ID)) > 1 && t.Context().Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if list = e.updates(p.ID); len(list) != 1 || list[0].SCMBranch != "dev" {
		t.Errorf("updates after cleanup = %+v", list)
	}

	e.must(e.remove(p.ID))
	if n := e.value("SELECT count(*) FROM unified_jobs"); n != 0 {
		t.Errorf("%d jobs are left", n)
	}
}

func TestDeleteOrganization(t *testing.T) {
	e := newEnv(t)
	p, err := e.create(Project{Name: "p", Settings: gitSettings("https://example.com/a.git")})
	e.must(err)
	ids := identity.New(e.pool, password.New(password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}, 0), nil)
	var active *core.ActiveJobsError
	if err := ids.DeleteOrganization(t.Context(), nil, e.org); !errors.As(err, &active) {
		t.Errorf("delete with an active update = %v", err)
	}
	e.finish(e.updates(p.ID)[0].ID, job.Successful)
	e.must(ids.DeleteOrganization(t.Context(), nil, e.org))
	if n := e.value("SELECT (SELECT count(*) FROM projects) + (SELECT count(*) FROM unified_jobs)"); n != 0 {
		t.Errorf("%d rows are left", n)
	}
	if n := e.value("SELECT count(*) FROM activity_stream WHERE object_type = 'project' AND operation = 'delete'"); n != 1 {
		t.Errorf("%d activity entries for the project", n)
	}
}

func TestDependOnUpdate(t *testing.T) {
	e := newEnv(t)
	p, err := e.create(Project{Name: "p", Settings: gitSettings("https://example.com/a.git")})
	e.must(err)
	first := e.updates(p.ID)[0].ID
	// depend 建立一個工作，回傳它等待的工作，沒有時是 0。
	depend := func() int64 {
		t.Helper()
		var id int64
		e.must(e.tx(func(ctx context.Context, tx pgx.Tx) error {
			j, err := job.Create(ctx, tx, nil, job.Params{Type: job.TypeJob, Name: "j"})
			if err != nil {
				return err
			}
			id = j.ID
			return errors.Join(e.svc.DependOnUpdate(ctx, tx, nil, p.ID, id), job.Start(ctx, tx, id))
		}))
		return e.value("SELECT coalesce(max(depends_on_id), 0) FROM unified_job_dependencies WHERE job_id = $1", id)
	}
	if got := depend(); got != 0 {
		t.Errorf("without scm_update_on_launch the job waits for %d", got)
	}
	e.must(e.update(p.ID, Changes{SCMUpdateOnLaunch: new(true), SCMUpdateCacheTimeout: new(int32(3600))}))
	if got := depend(); got != first {
		t.Errorf("active update: the job waits for %d, want %d", got, first)
	}
	e.finish(first, job.Successful)
	if got := depend(); got != 0 {
		t.Errorf("fresh update: the job waits for %d", got)
	}
	e.exec("UPDATE unified_jobs SET finished = now() - interval '2 hours' WHERE id = $1", first)
	second := depend()
	if u := e.updates(p.ID); second <= first || u[len(u)-1].ID != second || u[len(u)-1].LaunchType != LaunchDependency {
		t.Errorf("stale update: the job waits for %d, updates %+v", second, u)
	}
	e.finish(second, job.Failed)
	if got := depend(); got <= second {
		t.Errorf("failed update: the job waits for %d", got)
	}
	if n := e.value("SELECT count(*) FROM activity_stream WHERE object_type = 'project_update'"); n != 0 {
		t.Errorf("%d activity entries for automatic updates", n)
	}
}

func TestValidate(t *testing.T) {
	e := newEnv(t)
	for name, c := range map[string]struct {
		p           Project
		field, want string
	}{
		"type":      {Project{Name: "p", Settings: Settings{SCMType: "svn", SCMURL: "https://example.com/a"}}, "scm_type", "Only git"},
		"no url":    {Project{Name: "p", Settings: gitSettings(" ")}, "scm_url", "required"},
		"password":  {Project{Name: "p", Settings: gitSettings("https://u:secret@example.com/a")}, "scm_url", "must not contain a password"},
		"token":     {Project{Name: "p", Settings: gitSettings("https://secret@example.com/a")}, "scm_url", "without a credential"},
		"file":      {Project{Name: "p", Settings: gitSettings("file:///etc")}, "scm_url", "Invalid SCM URL"},
		"NUL":       {Project{Name: "p\x00", Settings: gitSettings("https://example.com/a")}, "name", ""},
		"long name": {Project{Name: strings.Repeat("x", 513), Settings: gitSettings("https://example.com/a")}, "name", "512"},
		"timeout":   {Project{Name: "p", Settings: Settings{SCMType: "git", SCMURL: "https://example.com/a", Timeout: -1}}, "timeout", "greater"},
	} {
		_, err := e.create(c.p)
		ve, ok := errors.AsType[*core.ValidationError](err)
		if !ok || !strings.Contains(err.Error(), c.field) || !strings.Contains(err.Error(), c.want) || strings.Contains(ve.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err := e.create(Project{Name: "p", Settings: gitSettings("https://example.com/a")})
	e.must(err)
	if _, err := e.create(Project{Name: "p", Settings: gitSettings("https://example.com/a")}); err == nil {
		t.Error("a duplicate name was accepted")
	} else if _, ok := errors.AsType[*core.ValidationError](err); !ok {
		t.Errorf("duplicate name: %v", err)
	}
}

func TestRedirectsCredential(t *testing.T) {
	with := func(url string, cred *int64) Project {
		s := gitSettings(url)
		s.CredentialID = cred
		return Project{Settings: s}
	}
	in := func(p Project, org int64, env *int64) Project {
		p.OrganizationID, p.DefaultEnvironmentID = org, env
		return p
	}
	one := new(int64(1))
	x := with("https://a/x", one)
	for _, c := range []struct {
		cur, next Project
		want      bool
	}{
		{with("https://a/x", one), with("https://a/x", new(int64(1))), false},
		{with("https://a/x", one), with("https://a/y", one), true},
		{with("https://a/x", one), with("https://b/x", one), true},
		{with("https://a/x", nil), with("https://b/x", nil), false},
		{with("https://a/x", one), with("https://b/x", nil), false},
		{with("https://a/x", one), with("https://b/x", new(int64(2))), false}, // 新的 credential 另外檢查
		{in(x, 1, one), in(x, 1, new(int64(1))), false},
		{in(x, 1, one), in(x, 1, new(int64(2))), true},
		{in(x, 1, nil), in(x, 1, one), true},
		{in(x, 1, one), in(x, 1, nil), true},
		{in(x, 1, nil), in(x, 2, nil), true}, // 改用新組織的預設
		{in(x, 1, one), in(x, 2, one), false},
	} {
		if got := RedirectsCredential(c.cur, c.next); got != c.want {
			t.Errorf("%+v → %+v = %v", c.cur, c.next, got)
		}
	}
}

// roles 與 collections 不是可以讀取的目錄時，視為沒有 requirements.yml。
func TestRequirementsWithoutDirectory(t *testing.T) {
	dir := t.TempDir()
	for _, err := range []error{
		os.WriteFile(filepath.Join(dir, "collections"), nil, 0o600),
		os.Symlink("/etc", filepath.Join(dir, "roles")),
		os.WriteFile(filepath.Join(dir, "requirements.yml"), []byte("a"), 0o600),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	files, _, err := Requirements(root.FS(), true, true)
	if err != nil || len(files) != 1 || files[0].Path != "requirements.yml" {
		t.Errorf("requirements = %v, %v", files, err)
	}
}

func TestContent(t *testing.T) {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	play := file("---\n- hosts: all\n")
	fsys := fstest.MapFS{
		"site.yml": play, "Alpha.yaml": file("- import_playbook: x.yml\r\n"), "sub/deep.yml": play, "vault.yml": file("$ANSIBLE_VAULT;1.1;AES256\n00"),
		"vars.yml": file("a: 1\n"), "site.txt": play, ".github/ci.yml": play, "roles/r/tasks/main.yml": play, "group_vars/all.yml": play,
		"link.yml": {Data: []byte("site.yml"), Mode: 0o777 | 1<<27},
	}
	got, err := FindPlaybooks(fsys)
	if want := []string{"Alpha.yaml", "site.yml", "sub/deep.yml", "vault.yml"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("playbooks = %v, %v, want %v", got, err, want)
	}

	if files, hash, err := Requirements(fsys, true, true); len(files) != 0 || hash != "" || err != nil {
		t.Errorf("without requirements = %v, %q, %v", files, hash, err)
	}
	fsys["requirements.yml"], fsys["roles/requirements.yml"], fsys["collections/requirements.yaml"] = file("a"), file("b"), file("c")
	files, all, err := Requirements(fsys, true, true)
	want := []RequirementsFile{
		{"roles/requirements.yml", []string{"role", "install"}}, {"collections/requirements.yaml", []string{"collection", "install"}}, {"requirements.yml", []string{"install"}},
	}
	if err != nil || !reflect.DeepEqual(files, want) {
		t.Errorf("requirements = %v, %v", files, err)
	}
	if files, hash, _ := Requirements(fsys, true, false); len(files) != 1 || hash == all {
		t.Errorf("only roles = %v", files)
	}
	fsys["requirements.yml"] = file("changed")
	if _, hash, _ := Requirements(fsys, true, true); hash == all {
		t.Error("the hash did not change with the content")
	}
}
