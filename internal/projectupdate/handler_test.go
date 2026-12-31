package projectupdate

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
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

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == project.HelperCommand {
		os.Exit(project.Helper(os.Stdin, os.Stdout))
	}
	_ = os.Setenv("GORACE", "atexit_sleep_ms=0") // 每個子行程結束前預設等待 1 秒
	os.Exit(m.Run())
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type env struct {
	*testing.T
	pool    *pgxpool.Pool
	h       *Handler
	org     int64
	repo    string // git 的工作目錄
	url     string
	project project.Project
	log     []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	pool := migrated.NewPool(t)
	keys, err := secret.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	must(t, err)
	must(t, secret.RegisterKeys(t.Context(), pool, keys))
	store := settings.NewStore(settings.NewDefaultRegistry(), pool, keys, slog.New(slog.DiscardHandler))
	creds := credential.New(pool, keys)
	snapshots := snapshot.NewPostgres(pool)
	cache, err := snapshot.NewCache(snapshots, t.TempDir(), 0)
	must(t, err)
	t.Cleanup(func() { _ = cache.Close() })
	e := &env{T: t, pool: pool, h: New(Config{
		Projects: project.New(pool), Credentials: creds, Environments: executionenv.New(pool, creds, store), Settings: store,
		Fetcher: project.Fetcher{TempDir: t.TempDir(), AllowLocal: true}, Snapshots: snapshots, Cache: cache, TempDir: t.TempDir(),
	})}

	root := t.TempDir()
	e.repo = filepath.Join(root, "demo.git")
	must(t, os.Mkdir(e.repo, 0o755))
	e.git("init", "-q", "-b", "main", ".")
	backend, err := exec.CommandContext(t.Context(), "git", "--exec-path").Output()
	must(t, err)
	srv := httptest.NewServer(&cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(backend)), "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*"},
	})
	t.Cleanup(srv.Close)
	e.url = srv.URL + "/demo.git"

	must(t, pool.QueryRow(t.Context(), "INSERT INTO organizations (name) VALUES ('o') RETURNING id").Scan(&e.org))
	e.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		e.project, err = e.h.Projects.Create(ctx, tx, nil, project.Project{Name: "p", OrganizationID: e.org, Settings: project.Settings{SCMType: "git", SCMURL: e.url}})
		return err
	})
	return e
}

func (e *env) tx(f func(ctx context.Context, tx pgx.Tx) error) {
	e.Helper()
	must(e.T, pgx.BeginFunc(e.Context(), e.pool, func(tx pgx.Tx) error { return f(e.Context(), tx) }))
}

func (e *env) git(args ...string) string {
	e.Helper()
	cmd := exec.CommandContext(e.Context(), "git", args...)
	cmd.Dir = e.repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit 寫入檔案並 commit，回傳 SHA。
func (e *env) commit(files map[string]string) string {
	e.Helper()
	for name, content := range files {
		p := filepath.Join(e.repo, name)
		must(e.T, os.MkdirAll(filepath.Dir(p), 0o755))
		must(e.T, os.WriteFile(p, []byte(content), 0o644))
	}
	e.git("add", "-A")
	e.git("commit", "-q", "-m", "c")
	return e.git("rev-parse", "HEAD")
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

// prepare 啟動並準備一次 update。
func (e *env) prepare(ctx context.Context) (project.Update, *jobcontrol.Prepared, error) {
	e.Helper()
	var u project.Update
	e.tx(func(ctx context.Context, tx pgx.Tx) error {
		p, err := e.h.Projects.Lock(ctx, tx, e.project.ID, project.Changes{})
		if err != nil {
			return err
		}
		u, err = e.h.Projects.Launch(ctx, tx, nil, p)
		return err
	})
	e.log = nil
	p, err := e.h.Prepare(ctx, u.Job, func(s string) { e.log = append(e.log, s) })
	return u, p, err
}

// finish 寫入結果並釋放資源，回傳 project。
func (e *env) finish(p *jobcontrol.Prepared) project.WithUpdates {
	e.Helper()
	e.tx(p.Save)
	must(e.T, p.Close())
	return e.current()
}

func (e *env) current() project.WithUpdates {
	e.Helper()
	found, err := e.h.Projects.ByID(e.Context(), []int64{e.project.ID})
	must(e.T, err)
	return found[e.project.ID]
}

// files 是快照中的檔案。
func (e *env) files(p project.WithUpdates) map[string]string {
	e.Helper()
	d, err := e.h.Cache.Open(e.Context(), snapshot.Key{ProjectID: p.ID, Revision: p.SCMRevision, Requirements: p.Requirements})
	must(e.T, err)
	defer func() { _ = d.Close() }()
	out := map[string]string{}
	must(e.T, fs.WalkDir(d.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		b, err := fs.ReadFile(d.FS(), name)
		out[name] = string(b)
		return err
	}))
	return out
}

func failure(t *testing.T, err error) *jobcontrol.Failure {
	t.Helper()
	f, ok := errors.AsType[*jobcontrol.Failure](err)
	if !ok {
		t.Fatalf("error = %v, want a Failure", err)
	}
	return f
}

const playbook = "- hosts: all\n  tasks: []\n"

func TestWithoutRequirements(t *testing.T) {
	e := newEnv(t)
	first := e.commit(map[string]string{"site.yml": playbook, "README.md": "x"})
	_, p, err := e.prepare(t.Context())
	must(t, err)
	if !p.Local {
		t.Error("the update was sent to an execution node")
	}
	got := e.finish(p)
	if got.SCMRevision != first || got.Requirements != "" {
		t.Errorf("project = %+v", got)
	}
	if books, err := e.h.Projects.Playbooks(t.Context(), got.ID); err != nil || !slices.Equal(books, []string{"site.yml"}) {
		t.Errorf("playbooks = %v, %v", books, err)
	}
	if f := e.files(got); f["project/site.yml"] != playbook || len(f) != 2 {
		t.Errorf("snapshot = %v", f)
	}

	// 相同的 revision 從快照讀取，不需要下載。
	_, p, err = e.prepare(t.Context())
	must(t, err)
	if out := strings.Join(e.log, "\n"); !p.Local || !strings.Contains(out, "existing source of revision "+first) || strings.Contains(out, "Checked out") {
		t.Errorf("second update: %s", out)
	}
	e.finish(p)

	second := e.commit(map[string]string{"new.yml": playbook})
	_, p, err = e.prepare(t.Context())
	must(t, err)
	if got := e.finish(p); got.SCMRevision != second {
		t.Errorf("revision = %s, want %s", got.SCMRevision, second)
	}
}

func TestFailures(t *testing.T) {
	e := newEnv(t)
	good := e.commit(map[string]string{"site.yml": playbook})
	_, p, err := e.prepare(t.Context())
	must(t, err)
	e.finish(p)

	e.exec("UPDATE projects SET scm_branch = 'missing'")
	_, _, err = e.prepare(t.Context())
	if f := failure(t, err); !f.Failed || !strings.Contains(f.Explanation, "missing") || !strings.Contains(strings.Join(e.log, "\n"), "ERROR: ") {
		t.Errorf("missing branch: %+v, %v", f, e.log)
	}

	e.exec("UPDATE projects SET scm_branch = '', timeout = 1")
	e.h.git <- struct{}{} // 等不到執行 git 的順序
	_, _, err = e.prepare(t.Context())
	<-e.h.git
	if f := failure(t, err); !f.Failed || f.Explanation != explainTimeout {
		t.Errorf("timeout: %+v", f)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := e.prepare(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}

	e.exec("UPDATE projects SET timeout = 0")
	e.commit(map[string]string{"requirements.yml": "roles: []\n"})
	e.exec("DELETE FROM execution_environments")
	_, _, err = e.prepare(t.Context())
	if f := failure(t, err); f.Failed || !strings.Contains(f.Explanation, "No execution environment") {
		t.Errorf("no execution environment: %+v", f)
	}
	if got := e.current(); got.SCMRevision != good {
		t.Errorf("a failed update changed the revision to %s", got.SCMRevision)
	}
}

// archive 建立 artifacts 的 zip；名稱以 / 結尾的是目錄，以 @ 開頭的是 symlink。
func archive(t *testing.T, entries ...[2]string) *zip.Reader {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, entry := range entries {
		name, link := strings.CutPrefix(entry[0], "@")
		h := &zip.FileHeader{Name: name, Modified: time.Date(2024, 1, 2, 3, 4, 6, 0, time.UTC)}
		switch {
		case link:
			h.SetMode(fs.ModeSymlink | 0o777)
		case strings.HasSuffix(name, "/"):
			h.SetMode(fs.ModeDir | 0o755)
		case strings.HasSuffix(name, ".sh"):
			h.SetMode(0o755)
		default:
			h.SetMode(0o600)
		}
		w, err := zw.CreateHeader(h)
		must(t, err)
		_, err = io.WriteString(w, entry[1])
		must(t, err)
	}
	must(t, zw.Close())
	zr, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
	must(t, err)
	return zr
}

func TestInstall(t *testing.T) {
	e := newEnv(t)
	e.commit(map[string]string{"site.yml": playbook, "collections/requirements.yml": "collections: []\n", "roles/requirements.yml": "[]\n"})
	e.set(settings.GalaxyTaskEnv, map[string]string{"HTTPS_PROXY": "http://proxy"})
	e.set(settings.GalaxyIgnoreCerts, true)
	const hosts = "git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPUa0zGbB5jEmtqHhfnkgNBVDIXHDRLvHdOPSJ0hrVGy\n"
	e.set(settings.ProjectSSHKnownHosts, hosts)
	_, p, err := e.prepare(t.Context())
	must(t, err)
	if p.Local || p.ExecutionEnvironmentID == nil || p.Job.Kwargs["container_image"] == nil {
		t.Fatalf("prepared = %+v", p)
	}
	must(t, fstest.TestFS(p.Job.PrivateDataDir, "project/install.yml", "source/site.yml", "inventory/hosts", "env/extravars"))
	must(t, runner.Transmit(io.Discard, p.Job))
	if b, _ := fs.ReadFile(p.Job.PrivateDataDir, "project/known_hosts"); string(b) != hosts {
		t.Errorf("known_hosts = %q", b)
	}
	vars, err := fs.ReadFile(p.Job.PrivateDataDir, "env/extravars")
	must(t, err)
	for _, want := range []string{`"HTTPS_PROXY":"http://proxy"`, `"ANSIBLE_GALAXY_IGNORE":"True"`, "StrictHostKeyChecking=yes",
		`{"path":"roles/requirements.yml","command":["role","install"]}`, `{"path":"collections/requirements.yml","command":["collection","install"]}`} {
		if !strings.Contains(string(vars), want) {
			t.Errorf("extra vars do not contain %s: %s", want, vars)
		}
	}
	must(t, p.Artifacts(t.Context(), archive(t, [2]string{"rc", "0"}, [2]string{"requirements_collections/", ""},
		[2]string{"requirements_collections/a/run.sh", "sh"}, [2]string{"@requirements_roles/r/link", "../../../etc"}, [2]string{"../escape", "x"})))
	got := e.finish(p)
	if f := e.files(got); got.Requirements == "" || f["requirements_collections/a/run.sh"] != "sh" || f["project/site.yml"] != playbook || len(f) != 4 {
		t.Errorf("snapshot = %v, project = %+v", f, got)
	}

	// 相同的 requirements 不重新安裝，除非設定 scm_delete_on_update。
	_, p, err = e.prepare(t.Context())
	must(t, err)
	if !p.Local {
		t.Error("installed again")
	}
	e.finish(p)
	e.exec("UPDATE projects SET scm_delete_on_update = true")
	_, p, err = e.prepare(t.Context())
	must(t, err)
	if p.Local {
		t.Fatal("scm_delete_on_update did not install again")
	}
	must(t, p.Artifacts(t.Context(), archive(t, [2]string{"requirements_collections/a/new", "2"})))
	// 工作結束的交易成功之前，project 使用原本的內容。
	if f := e.files(e.current()); f["requirements_collections/a/run.sh"] != "sh" || f["requirements_collections/a/new"] != "" {
		t.Errorf("snapshot before the update finished = %v", f)
	}
	if f := e.files(e.finish(p)); f["requirements_collections/a/new"] != "2" || f["requirements_collections/a/run.sh"] != "" {
		t.Errorf("replaced snapshot = %v", f)
	}

	// 關閉安裝時沒有 requirements。
	e.set(settings.RolesEnabled, false)
	e.set(settings.CollectionsEnabled, false)
	_, p, err = e.prepare(t.Context())
	must(t, err)
	if !p.Local {
		t.Error("installed although it is disabled")
	}
	if got := e.finish(p); got.Requirements != "" {
		t.Errorf("requirements = %q", got.Requirements)
	}
}

func TestExtract(t *testing.T) {
	for name, c := range map[string]struct {
		entries [][2]string
		want    string
	}{
		"traversal":     {[][2]string{{"requirements_roles/../../x", ""}}, "invalid path"},
		"top link":      {[][2]string{{"@requirements_roles", "/etc"}}, "invalid path"},
		"duplicate":     {[][2]string{{"requirements_roles/a", "1"}, {"requirements_roles/a", "2"}}, "more than once"},
		"through link":  {[][2]string{{"@requirements_roles/a", "/tmp"}, {"requirements_roles/a/b", "2"}}, "extract"},
		"too large":     {[][2]string{{"requirements_roles/a", strings.Repeat("x", 11)}}, "larger than 10 bytes"},
		"too many":      {[][2]string{{"requirements_roles/a", ""}, {"requirements_roles/b", ""}, {"requirements_roles/c", ""}, {"requirements_roles/d", ""}}, "more than 4 files"},
		"deep":          {[][2]string{{"requirements_roles/a/b/c/d", ""}}, "more than 4 files"},
		"long link":     {[][2]string{{"@requirements_roles/a", strings.Repeat("x", 11)}}, "larger than 10 bytes"},
		"other ignored": {[][2]string{{"stdout", strings.Repeat("x", 11)}, {"requirements_roles/a", "1"}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			must(t, err)
			defer func() { _ = root.Close() }()
			err = extract(t.Context(), root, archive(t, c.entries...), limits{size: 10, files: 4})
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("error = %v, want %q", err, c.want)
			}
		})
	}
}

func TestSnapshotDeleted(t *testing.T) {
	e := newEnv(t)
	e.commit(map[string]string{"site.yml": playbook})
	_, p, err := e.prepare(t.Context())
	must(t, err)
	e.finish(p)
	e.exec("DELETE FROM project_snapshots")
	if _, err := e.h.Snapshots.Find(t.Context(), e.project.ID, e.current().SCMRevision); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	_, p, err = e.prepare(t.Context())
	must(t, err)
	e.files(e.finish(p))
}

// 啟動之後才修改的 execution environment 不會收到 update 的 credential。
func TestInstallEnvironment(t *testing.T) {
	e := newEnv(t)
	e.commit(map[string]string{"requirements.yml": "collections: []\n"})
	var before, after int64
	for name, id := range map[string]*int64{"before": &before, "after": &after} {
		must(t, e.pool.QueryRow(t.Context(), "INSERT INTO execution_environments (name, image) VALUES ($1, 'example.com/ee') RETURNING id", name).Scan(id))
	}
	e.exec("UPDATE projects SET default_environment_id = $1", before)
	var u project.Update
	e.tx(func(ctx context.Context, tx pgx.Tx) error {
		p, err := e.h.Projects.Lock(ctx, tx, e.project.ID, project.Changes{})
		if err != nil {
			return err
		}
		u, err = e.h.Projects.Launch(ctx, tx, nil, p)
		return err
	})
	e.exec("UPDATE projects SET default_environment_id = $1, credential_id = NULL", after)
	p, err := e.h.Prepare(t.Context(), u.Job, func(string) {})
	must(t, err)
	defer func() { _ = p.Close() }()
	if p.ExecutionEnvironmentID == nil || *p.ExecutionEnvironmentID != before {
		t.Errorf("execution environment = %v, want %d", p.ExecutionEnvironmentID, before)
	}
}

// 伺服器不回應時，安裝在 update 的期限結束。
func TestCompatInstallTimeout(t *testing.T) {
	argv := strings.Fields(os.Getenv("PLAYCUE_TEST_RUNNER_WORKER"))
	if len(argv) == 0 {
		t.Skip("PLAYCUE_TEST_RUNNER_WORKER is not set; skipping compatibility test with ansible-runner worker")
	}
	e := newEnv(t)
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	defer srv.Close()
	defer close(hang)
	e.commit(map[string]string{"site.yml": playbook, "requirements.yml": "collections:\n  - {name: " + srv.URL + "/x.tar.gz, type: url}\n"})
	e.exec("UPDATE projects SET timeout = 8")
	u, p, err := e.prepare(t.Context())
	must(t, err)
	defer func() { _ = p.Close() }()
	for _, k := range []string{"process_isolation", "process_isolation_executable", "container_image", "container_options"} {
		delete(p.Job.Kwargs, k) // 直接在本機執行，不使用容器
	}
	work, err := (&executortest.Local{Command: argv, Dir: t.TempDir()}).Submit(t.Context(), executor.NewID(u.ID), p.Job)
	must(t, err)
	defer func() { _ = work.Release(context.WithoutCancel(t.Context())) }()
	out, err := work.Results(t.Context())
	must(t, err)
	defer func() { _ = out.Close() }()
	res, err := runner.Process(out, runner.Handler{})
	if err != nil || res.Status.Status != "timeout" {
		t.Errorf("result = %+v, %v, want timeout", res.Status, err)
	}
}

// 以實際的 ansible-runner worker 安裝 role 與 collection，指令由 PLAYCUE_TEST_RUNNER_WORKER 指定，未設定時略過。
func TestCompatInstall(t *testing.T) {
	argv := strings.Fields(os.Getenv("PLAYCUE_TEST_RUNNER_WORKER"))
	if len(argv) == 0 {
		t.Skip("PLAYCUE_TEST_RUNNER_WORKER is not set; skipping compatibility test with ansible-runner worker")
	}
	e := newEnv(t)
	// 都從 project 中的目錄或 git 安裝，不連到 Galaxy。
	e.commit(map[string]string{"tasks/main.yml": "[]\n", "meta/main.yml": "galaxy_info: {author: t, description: d, license: MIT, min_ansible_version: '2.9'}\ndependencies: []\n"})
	roleRepo := e.url
	e.git("checkout", "-q", "--orphan", "project")
	e.git("rm", "-rqf", ".")
	e.commit(map[string]string{
		"site.yml":               playbook,
		"coll/galaxy.yml":        "namespace: demo\nname: hello\nversion: 1.0.0\nreadme: README.md\nauthors: [t]\n",
		"coll/README.md":         "x",
		"coll/plugins/x.py":      "",
		"requirements.yml":       "collections:\n  - {source: ./coll, type: dir}\n",
		"roles/requirements.yml": "- {src: " + roleRepo + ", scm: git, version: main, name: demo_role}\n",
	})
	// 私鑰載入 ssh-agent 之後就刪除，collection 中的 symlink 讀不到它。
	must(t, os.Symlink("../../env/ssh_key", filepath.Join(e.repo, "coll", "leak")))
	e.commit(nil)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	block, err := ssh.MarshalPrivateKey(key, "")
	must(t, err)
	private := string(pem.EncodeToMemory(block))
	var typ int64
	must(t, e.pool.QueryRow(t.Context(), "SELECT id FROM credential_types WHERE namespace = 'scm'").Scan(&typ))
	cred, err := e.h.Credentials.Create(t.Context(), nil, credential.Credential{Name: "key", OrganizationID: &e.org, CredentialTypeID: typ},
		credential.Inputs{"ssh_key_data": private}, 0)
	must(t, err)
	e.exec("UPDATE projects SET scm_branch = 'project', credential_id = $1", cred.ID)
	u, p, err := e.prepare(t.Context())
	must(t, err)
	if !slices.Contains(p.Secrets, private) {
		t.Error("the private key is not masked")
	}
	for _, k := range []string{"process_isolation", "process_isolation_executable", "container_image", "container_options"} {
		delete(p.Job.Kwargs, k) // 直接在本機執行，不使用容器
	}
	id := executor.NewID(u.ID)
	work, err := (&executortest.Local{Command: argv, Dir: t.TempDir()}).Submit(t.Context(), id, p.Job)
	must(t, err)
	defer func() { _ = work.Release(context.WithoutCancel(t.Context())) }()
	out, err := work.Results(t.Context())
	must(t, err)
	defer func() { _ = out.Close() }()
	var stdout strings.Builder
	res, err := runner.Process(out, runner.Handler{
		Event:     func(ev runner.Event) error { stdout.WriteString(ev.Stdout + "\n"); return nil },
		Artifacts: func(zr *zip.Reader) error { return p.Artifacts(t.Context(), zr) },
	})
	if err != nil || res.Status.Status != "successful" {
		t.Fatalf("result = %+v, %v\n%s", res.Status, err, stdout.String())
	}
	f := e.files(e.finish(p))
	for _, name := range []string{"project/site.yml", "requirements_collections/ansible_collections/demo/hello/plugins/x.py", "requirements_roles/demo_role/tasks/main.yml"} {
		if _, ok := f[name]; !ok {
			t.Errorf("%s is missing: %v", name, slices.Sorted(maps.Keys(f)))
		}
	}
	for name := range f {
		if strings.Contains(name, "/tmp/") || strings.Contains(f[name], "PRIVATE KEY") {
			t.Errorf("unexpected file %s", name)
		}
	}
}
