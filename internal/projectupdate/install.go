package projectupdate

import (
	"archive/zip"
	"context"
	_ "embed" // install.yml
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/jobcontrol"
	"github.com/elleryq/playcue/internal/runner"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/tempdir"
)

// 快照的頂層目錄。後兩個的名稱同 AWX，也是 artifacts 中安裝結果的目錄。
const (
	sourceDir      = "project"
	collectionsDir = "requirements_collections"
	rolesDir       = "requirements_roles"
)

//go:embed install.yml
var installPlaybook []byte

// install 準備在 execution environment 中安裝 requirements.yml 的工作。
func (u *update) install(ctx context.Context) (*jobcontrol.Prepared, error) {
	projects, err := u.Projects.ByID(ctx, []int64{u.ProjectID})
	if err != nil {
		return nil, err
	}
	p, ok := projects[u.ProjectID]
	if !ok {
		return nil, fmt.Errorf("project %d does not exist", u.ProjectID)
	}
	env, err := u.Environments.Resolve(ctx, executionenv.Sources{
		Environments: []*int64{p.DefaultEnvironmentID}, Organizations: []*int64{&p.OrganizationID},
	})
	if err != nil {
		return nil, unavailable(err)
	}
	params, err := u.Environments.Params(ctx, env)
	if err != nil {
		return nil, unavailable(err)
	}
	vars, err := u.vars(ctx)
	if err != nil {
		return nil, err
	}
	injected := &credential.Injection{}
	secrets := slices.Clone(params.Secrets)
	if u.cred != nil {
		if injected, err = credential.Inject(u.cred); err != nil {
			return nil, err
		}
		for _, field := range []string{"ssh_key_data", "ssh_key_unlock"} {
			if v := u.cred.Get(field); v != "" {
				secrets = append(secrets, v)
			}
		}
	}

	playbook := fileDir{"install.yml": installPlaybook}
	if u.hosts != "" {
		playbook["known_hosts"] = []byte(u.hosts)
	}
	envFiles := fileDir{"extravars": vars}
	for name, data := range injected.Files {
		dir, base := path.Split(name)
		if dir != "env/" {
			return nil, fmt.Errorf("unexpected credential file %s", name)
		}
		envFiles[base] = data
	}
	content := overlay{
		"source": u.source, "project": playbook, "env": envFiles,
		"inventory": fileDir{"hosts": []byte("localhost ansible_connection=local ansible_python_interpreter=\"{{ ansible_playbook_python }}\"\n")},
	}

	kwargs := maps.Clone(params.Kwargs)
	kwargs["ident"] = strconv.FormatInt(u.ID, 10)
	kwargs["playbook"] = "install.yml"
	kwargs["settings"] = map[string]any{"job_timeout": max(int(time.Until(u.deadline).Seconds()), 1)}
	if len(injected.Passwords) > 0 {
		kwargs["passwords"] = injected.Passwords
	}
	names := make([]string, len(u.files))
	for i, f := range u.files {
		names[i] = f.Path
	}
	u.log("Installing " + strings.Join(names, ", ") + " with execution environment " + env.Name)
	return &jobcontrol.Prepared{
		Job: runner.Job{Kwargs: kwargs, PrivateDataDir: content}, Secrets: secrets, ExecutionEnvironmentID: &env.ID,
		Artifacts: func(ctx context.Context, zr *zip.Reader) error {
			return u.limited(ctx, func(ctx context.Context) error { return u.store(ctx, zr) })
		},
	}, nil
}

func unavailable(err error) error {
	if e, ok := errors.AsType[*executionenv.UnavailableError](err); ok {
		return &jobcontrol.Failure{Explanation: e.Message}
	}
	return err
}

// vars 是 install.yml 的 extra vars。
func (u *update) vars(ctx context.Context) ([]byte, error) {
	env, err := u.Handler.Settings.Object(ctx, settings.GalaxyTaskEnv)
	if err != nil {
		return nil, err
	}
	env = maps.Clone(env)
	if env == nil {
		env = map[string]any{}
	}
	ignoreCerts, err := u.Handler.Settings.Bool(ctx, settings.GalaxyIgnoreCerts)
	if err != nil {
		return nil, err
	}
	if ignoreCerts {
		env["ANSIBLE_GALAXY_IGNORE"] = "True"
	}
	type file struct {
		Path    string   `json:"path"`
		Command []string `json:"command"`
	}
	files := make([]file, len(u.files))
	for i, f := range u.files {
		files[i] = file(f)
	}
	// 沒有終端機可以回答 git 與 ssh 的詢問。
	ssh := "ssh -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null"
	if u.hosts != "" {
		ssh = "ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -o GlobalKnownHostsFile=/dev/null -o UserKnownHostsFile={{ playbook_dir }}/known_hosts"
	}
	return json.Marshal(map[string]any{
		"requirements": files,
		"galaxy_env":   env,
		"ssh_env":      map[string]string{"GIT_SSH_COMMAND": ssh, "GIT_TERMINAL_PROMPT": "0"},
	})
}

// store 取出 artifacts 中安裝的內容，與原始碼一起存成快照。
func (u *update) store(ctx context.Context, zr *zip.Reader) error {
	tmp, err := tempdir.New(u.TempDir)
	if err != nil {
		return err
	}
	u.closers = append(u.closers, tmp.Close)
	dir := filepath.Join(tmp.Path(), "installed")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	u.closers = append([]func() error{root.Close}, u.closers...)
	if err := extract(ctx, root, zr, defaultLimits); err != nil {
		if e, ok := errors.AsType[*contentError](err); ok {
			return &jobcontrol.Failure{Explanation: "The installed roles and collections could not be saved: " + e.Error() + ".", Failed: true}
		}
		return err
	}
	content := overlay{sourceDir: u.source}
	for _, name := range []string{collectionsDir, rolesDir} {
		if _, err := root.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if content[name], err = fs.Sub(root.FS(), name); err != nil {
			return err
		}
	}
	if u.SCMDeleteOnUpdate {
		return u.Snapshots.Replace(ctx, u.key, content)
	}
	return u.Snapshots.Put(ctx, u.key, content)
}

// limits 是安裝的內容的上限，預設同原始碼的上限（ADR 0046）。
type limits struct {
	size  int64
	files int
}

var defaultLimits = limits{size: 1 << 30, files: 500_000}

// contentError 是安裝的內容不能接受的原因，可以顯示給使用者。
type contentError struct{ msg string }

func (e *contentError) Error() string { return e.msg }

// extract 把 zr 中安裝的 role 與 collection 解開到 root，其他的內容略過。內容來自執行節點，不可信任。
func extract(ctx context.Context, root *os.Root, zr *zip.Reader, max limits) error {
	left := max
	dirs := map[string]bool{} // 已經計算過的目錄，包含沒有列在 zip 中的上層目錄
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := strings.TrimSuffix(f.Name, "/")
		top, _, nested := strings.Cut(name, "/")
		if top != collectionsDir && top != rolesDir {
			continue
		}
		mode := f.Mode()
		if !fs.ValidPath(name) || !nested && !mode.IsDir() {
			return &contentError{fmt.Sprintf("invalid path %q", f.Name)}
		}
		if len(name) > maxPath {
			return &contentError{"a path is too long"}
		}
		dir := path.Dir(name)
		if mode.IsDir() {
			dir = name
		} else {
			left.files--
		}
		for ; dir != "." && !dirs[dir]; dir = path.Dir(dir) {
			dirs[dir] = true
			left.files--
		}
		if left.files < 0 {
			return &contentError{fmt.Sprintf("there are more than %d files", max.files)}
		}
		if err := extractFile(root, name, mode, f, &left.size); err != nil {
			switch {
			case errors.Is(err, errTooLarge):
				return &contentError{fmt.Sprintf("the content is larger than %d bytes", max.size)}
			case errors.Is(err, fs.ErrExist):
				return &contentError{fmt.Sprintf("%q appears more than once", f.Name)}
			}
			return fmt.Errorf("extract %q: %w", f.Name, err)
		}
	}
	return nil
}

var errTooLarge = errors.New("the content is too large")

// 路徑與 symlink 目標的長度上限。
const (
	maxPath = 4096
	maxLink = 4096
)

func extractFile(root *os.Root, name string, mode fs.FileMode, f *zip.File, left *int64) (err error) {
	if mode.IsDir() {
		return root.MkdirAll(name, 0o755)
	}
	if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	if !mode.IsRegular() && mode&fs.ModeSymlink == 0 {
		return nil // 裝置等特殊檔案，同 runner
	}
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	if mode&fs.ModeSymlink != 0 {
		target, err := io.ReadAll(io.LimitReader(r, maxLink+1))
		if err != nil {
			return err
		}
		if *left -= int64(len(target)); len(target) > maxLink || *left < 0 {
			return errTooLarge
		}
		return root.Symlink(string(target), name)
	}
	perm := fs.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	w, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	n, err := io.Copy(w, io.LimitReader(r, *left+1)) // zip 中記載的大小不可信任
	*left -= n
	if err == nil && *left < 0 {
		err = errTooLarge
	}
	if err := errors.Join(err, w.Close()); err != nil {
		return err
	}
	return root.Chtimes(name, f.Modified, f.Modified)
}
