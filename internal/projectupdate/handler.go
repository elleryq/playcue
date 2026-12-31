package projectupdate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/jobcontrol"
	"github.com/elleryq/playcue/internal/overlay"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/snapshot"
	"github.com/elleryq/playcue/internal/tempdir"
)

// Handler 實作 jobcontrol.Handler。以 New 建立。
type Handler struct {
	Config
	git chan struct{} // 執行中的 git 子行程
}

// Config 是 Handler 使用的服務，除了 TempDir 都是必填。
type Config struct {
	Projects     *project.Service
	Credentials  *credential.Service
	Environments *executionenv.Service
	Settings     *settings.Store
	// Fetcher 取得原始碼，KnownHosts 由設定決定。
	Fetcher   project.Fetcher
	Snapshots snapshot.Store
	Cache     *snapshot.Cache
	// TempDir 是暫存原始碼與安裝結果的目錄，空字串時是 os.TempDir。
	TempDir string
	// MaxGitOperations 是同時執行的 git 子行程的上限，至少是 1。
	MaxGitOperations int
}

// New 建立 Handler。
func New(c Config) *Handler {
	return &Handler{Config: c, git: make(chan struct{}, max(c.MaxGitOperations, 1))}
}

var _ jobcontrol.Handler = (*Handler)(nil)

const explainTimeout = "Job terminated due to timeout" // 同 AWX

var errTimeout = errors.New("the project update timed out")

// update 是進行中的 update。
type update struct {
	*Handler
	project.Update
	deadline time.Time
	log      func(string)
	cred     *credential.Values // 沒有 credential 時是 nil
	hosts    string             // PROJECT_SSH_KNOWN_HOSTS
	closers  []func() error

	source    fs.FS // 原始碼
	key       snapshot.Key
	files     []project.RequirementsFile
	playbooks []string
	staged    int64 // 要在 save 中啟用的快照，沒有時是 0
}

// Prepare 實作 jobcontrol.Handler：取得原始碼，不需要安裝 requirements.yml 時直接完成 update。
func (h *Handler) Prepare(ctx context.Context, j job.Job, log func(string)) (*jobcontrol.Prepared, error) {
	u := &update{Handler: h, log: log}
	var err error
	if u.Update, err = h.Projects.UpdateOf(ctx, j); err != nil {
		return nil, fmt.Errorf("read project update: %w", err)
	}
	limit := int64(u.Timeout)
	if limit == 0 {
		if limit, err = h.Settings.Int(ctx, settings.DefaultProjectUpdateTimeout); err != nil {
			return nil, err
		}
	}
	u.deadline = time.Now().Add(time.Duration(limit) * time.Second)
	var p *jobcontrol.Prepared
	err = u.limited(ctx, func(ctx context.Context) (err error) {
		p, err = u.prepare(ctx)
		return err
	})
	if err != nil {
		return nil, errors.Join(err, u.close())
	}
	p.Save, p.Close = u.save, u.close
	return p, nil
}

// limited 在期限內執行 fn，逾時的時候回傳逾時的說明。
func (u *update) limited(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithDeadlineCause(ctx, u.deadline, errTimeout)
	defer cancel()
	err := fn(ctx)
	if err != nil && errors.Is(context.Cause(ctx), errTimeout) {
		return &jobcontrol.Failure{Explanation: explainTimeout, Failed: true, Err: err}
	}
	return err
}

func (u *update) close() error {
	var errs []error
	for _, fn := range u.closers {
		errs = append(errs, fn())
	}
	u.closers = nil
	return errors.Join(errs...)
}

func (u *update) prepare(ctx context.Context) (*jobcontrol.Prepared, error) {
	if err := u.credential(ctx); err != nil {
		return nil, err
	}
	var err error
	if u.hosts, err = u.Handler.Settings.String(ctx, settings.ProjectSSHKnownHosts); err != nil {
		return nil, err
	}
	if err := u.fetch(ctx); err != nil {
		return nil, err
	}
	if err := u.inspect(ctx); err != nil {
		return nil, err
	}
	if !u.SCMDeleteOnUpdate {
		switch _, err := u.Snapshots.Use(ctx, u.key); {
		case err == nil:
			u.log("The content of this revision is already available; nothing to do.")
			return &jobcontrol.Prepared{Local: true}, nil
		case !errors.Is(err, core.ErrNotFound):
			return nil, err
		}
	}
	if len(u.files) == 0 {
		if err := u.Snapshots.Put(ctx, u.key, overlay.FS{sourceDir: u.source}); err != nil {
			return nil, err
		}
		u.log("Saved the project; it has no requirements to install.")
		return &jobcontrol.Prepared{Local: true}, nil
	}
	return u.install(ctx)
}

// credential 解密 project 的 credential。
func (u *update) credential(ctx context.Context) error {
	if u.CredentialID == nil {
		return nil
	}
	v, err := u.Credentials.Resolve(ctx, *u.CredentialID, nil)
	if e, ok := errors.AsType[*credential.MissingInputsError](err); ok {
		return &jobcontrol.Failure{Explanation: "The credential of this project is missing values for: " + strings.Join(e.Fields, ", ") + "."}
	}
	if errors.Is(err, core.ErrNotFound) {
		return &jobcontrol.Failure{Explanation: "The credential of this project no longer exists."}
	}
	if err != nil {
		return err
	}
	if v.Namespace != credential.NamespaceSCM { // 類型可能在設定之後改變
		return &jobcontrol.Failure{Explanation: "The credential of this project is not a Source Control credential."}
	}
	u.cred = v
	return nil
}

// fetch 取得原始碼，填入 source 與 key.Revision。這個 commit 已經有快照時從快照讀取。
func (u *update) fetch(ctx context.Context) error {
	src := project.Source{URL: u.SCMURL, Branch: u.SCMBranch, Refspec: u.SCMRefspec, Auth: project.AuthFrom(u.cred)}
	f := u.Fetcher
	f.KnownHosts = u.hosts
	u.log("Fetching " + project.DisplayURL(u.SCMURL))
	u.key.ProjectID = u.ProjectID
	rev, err := u.runGit(ctx, func() (string, error) { return f.Resolve(ctx, src) })
	if err != nil {
		return u.fetchFailed(ctx, err)
	}
	if rev != "" {
		ok, err := u.reuse(ctx, rev)
		if ok || err != nil {
			return err
		}
	}
	tmp, err := tempdir.New(u.TempDir)
	if err != nil {
		return err
	}
	u.closers = append(u.closers, tmp.Close)
	dir := filepath.Join(tmp.Path(), "source")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	if u.key.Revision, err = u.runGit(ctx, func() (string, error) { return f.Checkout(ctx, src, dir) }); err != nil {
		return u.fetchFailed(ctx, err)
	}
	u.log("Checked out revision " + u.key.Revision)
	u.source, err = u.openRoot(dir)
	return err
}

// openRoot 開啟 dir，內容中的 symlink 不能指向目錄之外。
func (u *update) openRoot(dir string) (fs.FS, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	u.closers = append([]func() error{root.Close}, u.closers...) // 在刪除目錄之前關閉
	return root.FS(), nil
}

// reuse 從 rev 既有的快照讀取原始碼；沒有快照時 ok 是 false。
func (u *update) reuse(ctx context.Context, rev string) (ok bool, err error) {
	key, err := u.Snapshots.Find(ctx, u.ProjectID, rev)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dir, err := u.Cache.Open(ctx, key)
	if errors.Is(err, core.ErrNotFound) { // 剛被刪除
		return false, nil
	}
	if err != nil {
		return false, err
	}
	u.closers = append(u.closers, dir.Close)
	u.source, err = fs.Sub(dir.FS(), sourceDir)
	u.key.Revision = rev
	u.log("Using the existing source of revision " + rev)
	return true, err
}

// runGit 執行 git 的操作，超過同時執行的上限時等待。
func (u *update) runGit(ctx context.Context, fn func() (string, error)) (string, error) {
	select {
	case u.git <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-u.git }()
	return fn()
}

// fetchFailed 把 git 的錯誤寫到輸出中，Fetcher 的錯誤訊息不包含憑證。
func (u *update) fetchFailed(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		u.log("ERROR: " + err.Error())
	}
	return &jobcontrol.Failure{Explanation: "The source of the project could not be fetched: " + err.Error(), Failed: true}
}

// inspect 找出原始碼中的 playbook 與 requirements.yml。
func (u *update) inspect(ctx context.Context) error {
	enabled, err := u.Handler.Settings.Bools(ctx, settings.RolesEnabled, settings.CollectionsEnabled)
	if err != nil {
		return err
	}
	if u.files, u.key.Requirements, err = project.Requirements(u.source, enabled[0], enabled[1]); err != nil {
		u.log("ERROR: " + err.Error())
		return &jobcontrol.Failure{Explanation: "The requirements of the project could not be read: " + err.Error(), Failed: true}
	}
	u.playbooks, err = project.FindPlaybooks(u.source)
	return err
}

// save 是 jobcontrol.Prepared.Save。
func (u *update) save(ctx context.Context, tx pgx.Tx) error {
	err := project.SaveResult(ctx, tx, u.Update, project.Result{Revision: u.key.Revision, Requirements: u.key.Requirements, Playbooks: u.playbooks})
	if err != nil || u.staged == 0 {
		return err
	}
	return u.Snapshots.Activate(ctx, tx, u.staged)
}
