// Package jobrun 準備 job template 的 job 要送到執行節點的內容（ADR 0053），對照 AWX 的 RunJob。
package jobrun

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"strconv"
	"strings"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/jobcontrol"
	"github.com/elleryq/playcue/internal/overlay"
	"github.com/elleryq/playcue/internal/runner"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/snapshot"
)

// Handler 實作 jobcontrol.Handler，所有欄位都是必填。
type Handler struct {
	Jobs         *jobtemplate.Service
	Projects     *project.Service
	Inventories  *inventory.Service
	Credentials  *credential.Service
	Environments *executionenv.Service
	Settings     *settings.Store
	Cache        *snapshot.Cache
}

var _ jobcontrol.Handler = (*Handler)(nil)

// 說明同 AWX。
const (
	explainInventory = "Job could not start because it does not have a valid inventory."
	explainProject   = "Job could not start because it does not have a valid project."
	explainJinja     = "Inline Jinja variables are not allowed."
)

func failed(explanation string) error {
	return &jobcontrol.Failure{Explanation: explanation, Failed: true}
}

// Prepare 實作 jobcontrol.Handler。
func (h *Handler) Prepare(ctx context.Context, uj job.Job, _ func(string)) (_ *jobcontrol.Prepared, err error) {
	j, err := h.Jobs.GetJob(ctx, uj.ID)
	if err != nil {
		return nil, fmt.Errorf("read job: %w", err)
	}
	inv, err := h.inventory(ctx, j)
	if err != nil {
		return nil, err
	}
	p, err := h.project(ctx, j)
	if err != nil {
		return nil, err
	}
	creds, err := h.credentials(ctx, j)
	if err != nil {
		return nil, err
	}
	env, err := h.Environments.Resolve(ctx, executionenv.Sources{
		Environments: []*int64{j.EnvironmentID, p.DefaultEnvironmentID}, Organizations: []*int64{&p.OrganizationID},
	})
	if err != nil {
		return nil, unavailable(err)
	}
	params, err := h.Environments.Params(ctx, env)
	if err != nil {
		return nil, unavailable(err)
	}
	secrets := params.Secrets
	for _, c := range creds {
		secrets = append(secrets, c.Secrets()...)
	}
	injected, err := credential.Inject(creds...)
	if err != nil {
		return nil, err
	}

	content, err := h.open(ctx, p.key)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, content.Close())
		}
	}()
	if err := h.Jobs.SetRevision(ctx, j.ID, p.key.Revision); err != nil {
		return nil, err
	}
	vars, err := h.extraVars(ctx, j, inv.name, p, injected)
	if err != nil {
		return nil, err
	}
	args, err := h.args(ctx, j, creds, injected)
	if err != nil {
		return nil, err
	}
	envFiles := overlay.Files{"extravars": {Data: vars}, "cmdline": {Data: []byte(cmdline(args))}}
	for name, data := range injected.Files {
		dir, base := path.Split(name)
		if dir != "env/" {
			return nil, fmt.Errorf("unexpected credential file %s", name)
		}
		envFiles[base] = overlay.File{Data: data}
	}
	ident := strconv.FormatInt(j.ID, 10)
	pdd := overlay.FS{
		"env":       envFiles,
		"inventory": overlay.Files{"hosts": {Data: inv.script, Mode: 0o700}},
		"cp":        overlay.Files{}, // ANSIBLE_SSH_CONTROL_PATH_DIR
	}
	if err := addSource(pdd, content.FS()); err != nil {
		return nil, err
	}
	if len(injected.SSHCertificate) > 0 { // ssh-add 從私鑰的旁邊載入，見 credential.Injection
		pdd["artifacts"] = overlay.FS{ident: overlay.Files{"ssh_key_data-cert.pub": {Data: injected.SSHCertificate}}}
	}
	environment, err := h.environment(ctx, j, p.key.Revision, pdd, injected)
	if err != nil {
		return nil, err
	}
	timeout := int64(j.Timeout)
	if timeout == 0 {
		if timeout, err = h.Settings.Int(ctx, settings.DefaultJobTimeout); err != nil {
			return nil, err
		}
	}

	kwargs := maps.Clone(params.Kwargs)
	kwargs["ident"] = ident
	kwargs["playbook"] = j.Playbook
	if strings.HasPrefix(j.Playbook, "-") {
		kwargs["playbook"] = "./" + j.Playbook // 不可以當作參數
	}
	kwargs["envvars"] = environment
	if timeout > 0 {
		kwargs["settings"] = map[string]any{"job_timeout": timeout}
	}
	if len(injected.Passwords) > 0 {
		kwargs["passwords"] = injected.Passwords
	}
	return &jobcontrol.Prepared{
		Job: runner.Job{Kwargs: kwargs, PrivateDataDir: pdd}, Secrets: secrets, Hosts: inv.hosts,
		ExecutionEnvironmentID: &env.ID, Close: content.Close,
	}, nil
}

func unavailable(err error) error {
	if e, ok := errors.AsType[*executionenv.UnavailableError](err); ok {
		return &jobcontrol.Failure{Explanation: e.Message}
	}
	return err
}

// source 是 job 使用的 project 內容。
type source struct {
	project.Project
	key snapshot.Key
}

// project 決定使用哪一個快照。等待期間 project 可能同步失敗或被刪除，所以再檢查一次。
func (h *Handler) project(ctx context.Context, j jobtemplate.Job) (*source, error) {
	if j.ProjectID == nil {
		return nil, failed(explainProject)
	}
	found, err := h.Projects.ByID(ctx, []int64{*j.ProjectID})
	if err != nil {
		return nil, err
	}
	p, ok := found[*j.ProjectID]
	if !ok {
		return nil, failed(explainProject)
	}
	out := &source{Project: p.Project, key: snapshot.Key{ProjectID: p.ID, Revision: p.SCMRevision, Requirements: p.Requirements}}
	if !p.SCMUpdateOnLaunch { // 有設定時由相依的 update 決定
		last, err := h.Projects.Latest(ctx, p.ID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if last.Status == job.Failed || last.Status == job.Error {
			return nil, failed("The project failed to synchronize while this job was waiting. Update the project and launch the job again.")
		}
	}
	if j.ProjectSync {
		gone := failed("The project update that fetched the branch for this job no longer exists.")
		if j.ProjectUpdateID == nil {
			return nil, gone
		}
		u, err := h.Projects.UpdateByID(ctx, *j.ProjectUpdateID)
		if errors.Is(err, core.ErrNotFound) {
			return nil, gone
		}
		if err != nil {
			return nil, err
		}
		out.key.Revision, out.key.Requirements = u.SCMRevision, u.Requirements
	}
	if out.key.Revision == "" {
		return nil, failed("Missing a revision to run due to failed project update.")
	}
	return out, nil
}

func (h *Handler) open(ctx context.Context, key snapshot.Key) (*snapshot.Dir, error) {
	dir, err := h.Cache.Open(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		return nil, failed("The content of the project is no longer available. Update the project and launch the job again.")
	}
	return dir, err
}

// addSource 把快照的內容加入 pdd。
func addSource(pdd overlay.FS, content fs.FS) error {
	for _, name := range []string{snapshot.SourceDir, snapshot.CollectionsDir, snapshot.RolesDir} {
		if _, err := fs.Stat(content, name); errors.Is(err, fs.ErrNotExist) && name != snapshot.SourceDir {
			continue
		} else if err != nil {
			return err
		}
		sub, err := fs.Sub(content, name)
		if err != nil {
			return err
		}
		pdd[name] = sub
	}
	return nil
}

// credentials 解密 job 的 credential。少了任何一個就不執行。
func (h *Handler) credentials(ctx context.Context, j jobtemplate.Job) ([]*credential.Values, error) {
	gone := failed("A credential used by this job has been deleted.")
	if len(j.Credentials) != int(j.CredentialCount) {
		return nil, gone
	}
	prompts, err := h.Jobs.CredentialPrompts(ctx, j)
	if err != nil {
		return nil, err
	}
	var out []*credential.Values
	for _, id := range j.Credentials {
		v, err := h.Credentials.Resolve(ctx, id, prompts[id])
		if e, ok := errors.AsType[*credential.MissingInputsError](err); ok {
			return nil, failed(fmt.Sprintf("Credential %d is missing values for: %s.", id, strings.Join(e.Fields, ", ")))
		}
		if errors.Is(err, core.ErrNotFound) {
			return nil, gone
		}
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// hasJinja 只看開頭的分隔字元：以完整的運算式比對時，運算式中的 } 或 % 會讓它漏掉。
func hasJinja(v string) bool {
	return strings.Contains(v, "{{") || strings.Contains(v, "{%") || strings.Contains(v, "{#")
}

// args 是 ansible-playbook 的參數。使用者提供的值都以 --name=value 傳遞，不會被當作其他參數。
func (h *Handler) args(ctx context.Context, j jobtemplate.Job, creds []*credential.Values, injected *credential.Injection) ([]string, error) {
	var args []string
	flag := func(name string, on bool) {
		if on {
			args = append(args, name)
		}
	}
	value := func(name, v string) { flag(name+"="+v, v != "") }

	flag("--check", j.JobType == "check")
	user := "root" // ansible 的預設是執行的使用者，在 execution environment 中沒有意義
	for _, c := range creds {
		if c.Namespace != credential.NamespaceMachine {
			continue
		}
		for _, field := range []string{"username", "become_method", "become_username"} {
			if hasJinja(c.Get(field)) { // ansible 會把它們當作範本
				return nil, &jobcontrol.Failure{Explanation: explainJinja}
			}
		}
		if c.Get("username") != "" {
			user = "" // 已經在 injected.Args 中
		}
	}
	value("--user", user)
	args = append(args, injected.Args...)
	flag("--become", j.BecomeEnabled)
	flag("--diff", j.DiffMode)
	forks := int64(j.Forks)
	limit, err := h.Settings.Int(ctx, settings.MaxForks)
	if err != nil {
		return nil, err
	}
	if limit > 0 {
		forks = min(forks, limit)
	}
	flag("--forks="+strconv.FormatInt(forks, 10), forks > 0)
	flag("--force-handlers", j.ForceHandlers)
	value("--limit", j.Limit)
	flag("-"+strings.Repeat("v", max(int(min(j.Verbosity, 5)), 0)), j.Verbosity > 0)
	value("--tags", j.JobTags)
	value("--skip-tags", j.SkipTags)
	value("--start-at-task", j.StartAtTask)
	return args, nil
}

// cmdline 組成 ansible-runner 以 shlex.split 解析的字串。
func cmdline(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'"'"'`) + "'"
	}
	return strings.Join(quoted, " ")
}

// private data dir 在 execution environment 中的位置。
const containerRoot = "/runner"

func (h *Handler) environment(ctx context.Context, j jobtemplate.Job, revision string, pdd overlay.FS, injected *credential.Injection) (map[string]string, error) {
	env := map[string]string{
		"ANSIBLE_FORCE_COLOR":               "True",
		"ANSIBLE_HOST_KEY_CHECKING":         "False",
		"ANSIBLE_INVENTORY_UNPARSED_FAILED": "True",
		"ANSIBLE_PARAMIKO_RECORD_HOST_KEYS": "False",
	}
	task, err := h.Settings.Object(ctx, settings.TaskEnv)
	if err != nil {
		return nil, err
	}
	for name, v := range task {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("setting %s: %s is not a string", settings.TaskEnv, name)
		}
		env[name] = s
	}
	maps.Copy(env, injected.Env)
	maps.Copy(env, map[string]string{
		"JOB_ID":                       strconv.FormatInt(j.ID, 10),
		"INVENTORY_ID":                 strconv.FormatInt(*j.InventoryID, 10),
		"PROJECT_REVISION":             revision,
		"ANSIBLE_RETRY_FILES_ENABLED":  "False",
		"ANSIBLE_SSH_CONTROL_PATH_DIR": containerRoot + "/cp",
		"MAX_EVENT_RES":                "700000",
	})
	searchPaths(env, pdd)
	return env, nil
}

// searchPaths 設定 role 與 collection 的路徑，依序是安裝的 requirements、環境變數或 project 的 ansible.cfg 指定的、ansible
// 的預設。環境變數會蓋過 ansible.cfg，所以要一起列出。
func searchPaths(env map[string]string, pdd overlay.FS) {
	config := ansibleConfig(pdd[snapshot.SourceDir])
	for _, p := range []struct {
		env, dir, defaults string
		keys               []string
	}{
		{"ANSIBLE_ROLES_PATH", snapshot.RolesDir, "~/.ansible/roles:/usr/share/ansible/roles:/etc/ansible/roles", []string{"roles_path"}},
		{"ANSIBLE_COLLECTIONS_PATH", snapshot.CollectionsDir, "~/.ansible/collections:/usr/share/ansible/collections", []string{"collections_path", "collections_paths"}},
	} {
		custom := env[p.env]
		for _, k := range p.keys {
			if custom == "" {
				custom = config[k]
			}
		}
		paths := []string{containerRoot + "/" + p.dir}
		if custom != "" {
			paths = append(paths, custom) // 相對路徑以 project 的目錄為準，與 ansible.cfg 相同
		}
		env[p.env] = strings.Join(append(paths, p.defaults), ":")
	}
}

// inventoryData 是送出的 inventory。
type inventoryData struct {
	name   string
	script []byte
	hosts  map[string]int64
}

func (h *Handler) inventory(ctx context.Context, j jobtemplate.Job) (*inventoryData, error) {
	if j.InventoryID == nil {
		return nil, failed(explainInventory)
	}
	found, err := h.Inventories.ByID(ctx, []int64{*j.InventoryID})
	if err != nil {
		return nil, err
	}
	inv, ok := found[*j.InventoryID]
	if !ok {
		return nil, failed(explainInventory)
	}
	data, err := h.Inventories.Data(ctx, inv.ID, inventory.DataOptions{HostVars: true, RemoteVars: true})
	if errors.Is(err, core.ErrNotFound) {
		return nil, failed(explainInventory)
	}
	if err != nil {
		return nil, err
	}
	out := &inventoryData{name: inv.Name, hosts: hostIDs(data)}
	out.script, err = inventoryScript(data)
	return out, err
}
