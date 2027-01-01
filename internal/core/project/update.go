package project

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// update 的 launch_type，值同 AWX。
const (
	LaunchManual     = "manual"
	LaunchDependency = "dependency" // 由等待它的 job 啟動
	LaunchSync       = "sync"       // 只給一個 job 使用，不改變 project 的內容與狀態
)

// Update 是一次 project update。
type Update struct {
	job.Job
	ProjectID int64
	Settings  // 啟動當時的設定
	// DefaultEnvironmentID 是啟動當時 project 的 execution environment。
	DefaultEnvironmentID *int64
	// SCMRevision 是取得的 commit，成功之後才有。
	SCMRevision string
	// Sync 表示只給一個 job 使用（LaunchSync）。Requirements 與 SCMRevision 是它的快照的識別，只有 UpdateOf 回傳它們。
	Sync         bool
	Requirements string
}

// ListUpdates 回傳符合查詢（以 UpdateSchema 組成）的一頁 update。
func (s *Service) ListUpdates(ctx context.Context, q *query.Query, limit, offset int) ([]Update, error) {
	type row struct {
		ID        int64 `db:"id"`
		ProjectID int64 `db:"project_id"`
		Settings
		DefaultEnvironmentID *int64 `db:"default_environment_id"`
		SCMRevision          string `db:"scm_revision"`
	}
	rows, err := store.List[row](ctx, s.conn, q, "{t}.id, {t}.project_id, {t}.scm_type, {t}.scm_url, {t}.scm_branch, {t}.scm_refspec, "+
		"{t}.scm_clean, {t}.scm_delete_on_update, {t}.credential_id, {t}.default_environment_id, {t}.timeout, {t}.scm_revision", limit, offset)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	jobs, err := job.ByID(ctx, s.conn, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Update, 0, len(rows))
	for _, r := range rows {
		if j, ok := jobs[r.ID]; ok { // 查詢期間可能被刪除
			out = append(out, Update{Job: j, ProjectID: r.ProjectID, Settings: r.Settings, DefaultEnvironmentID: r.DefaultEnvironmentID, SCMRevision: r.SCMRevision})
		}
	}
	return out, nil
}

// updateOf 回傳工作 j 的 update。
func updateOf(ctx context.Context, conn store.Conn, j job.Job) (Update, error) {
	r, err := db.New(conn).GetProjectUpdate(ctx, j.ID)
	return Update{Job: j, ProjectID: r.ProjectID, SCMRevision: r.ScmRevision, Sync: r.Sync, Requirements: r.Requirements,
		DefaultEnvironmentID: r.DefaultEnvironmentID, Settings: Settings{
			SCMType: r.ScmType, SCMURL: r.ScmUrl, SCMBranch: r.ScmBranch, SCMRefspec: r.ScmRefspec, SCMClean: r.ScmClean,
			SCMDeleteOnUpdate: r.ScmDeleteOnUpdate, CredentialID: r.CredentialID, Timeout: r.Timeout,
		}}, notFound(err)
}

// UpdateOf 回傳工作 j（類型是 job.TypeProjectUpdate）的 update。
func (s *Service) UpdateOf(ctx context.Context, j job.Job) (Update, error) {
	return updateOf(ctx, s.conn, j)
}

var updateAudit = audit.Define(audit.TypeProjectUpdate, []audit.Field[Update]{
	{Name: "name", Get: func(u Update) any { return u.Name }},
	{Name: "project", Get: func(u Update) any { return u.ProjectID }},
	{Name: "launch_type", Get: func(u Update) any { return u.LaunchType }},
	{Name: "scm_type", Get: func(u Update) any { return u.SCMType }},
	{Name: "scm_url", Get: func(u Update) any { return u.SCMURL }},
	{Name: "scm_branch", Get: func(u Update) any { return u.SCMBranch }},
	{Name: "scm_refspec", Get: func(u Update) any { return u.SCMRefspec }},
	{Name: "credential", Get: func(u Update) any { return u.CredentialID }},
	{Name: "cancel_flag", Get: func(u Update) any { return u.CancelFlag }},
})

// Launch 啟動使用者要求的 update 並記錄。p 必須是在交易 tx 中呼叫 Lock 的結果。
func (s *Service) Launch(ctx context.Context, tx pgx.Tx, actor *int64, p Project) (Update, error) {
	u, err := launch(ctx, tx, actor, p, LaunchManual, nil)
	if err != nil {
		return Update{}, err
	}
	return u, recordUpdate(ctx, tx, actor, audit.Create, u, updateAudit.Values(u))
}

// launch 啟動 update，不記錄（ADR 0052）。p 要先鎖住：排程依 id 的順序執行同一個 project 的 update。syncBranch 不是 nil 時是
// LaunchSync 使用的 branch。
func launch(ctx context.Context, tx pgx.Tx, actor *int64, p Project, launchType string, syncBranch *string) (Update, error) {
	j, err := job.Create(ctx, tx, actor, job.Params{
		Type: job.TypeProjectUpdate, Name: p.Name, Description: p.Description, LaunchType: launchType, OrganizationID: &p.OrganizationID,
	})
	if err != nil {
		return Update{}, err
	}
	if err := db.New(tx).CreateProjectUpdate(ctx, db.CreateProjectUpdateParams{ID: j.ID, ProjectID: p.ID, SyncBranch: syncBranch}); err != nil {
		return Update{}, err
	}
	if err := job.Start(ctx, tx, j.ID); err != nil {
		return Update{}, err
	}
	j.Status = job.Pending
	u := Update{Job: j, ProjectID: p.ID, Settings: p.Settings, DefaultEnvironmentID: p.DefaultEnvironmentID}
	if syncBranch != nil {
		u.SCMBranch, u.SCMDeleteOnUpdate, u.Sync = *syncBranch, false, true
	}
	return u, nil
}

// Sync 讓還沒啟動的工作 jobID 等待取得 branch 內容的 update，並回傳它。p 必須是在交易 tx 中呼叫 Lock 的結果。
func (s *Service) Sync(ctx context.Context, tx pgx.Tx, actor *int64, p Project, branch string, jobID int64) (Update, error) {
	u, err := launch(ctx, tx, actor, p, LaunchSync, &branch)
	if err != nil {
		return Update{}, err
	}
	return u, job.DependOn(ctx, tx, jobID, u.ID)
}

// Latest 是 project 最近一次的 update，不含 LaunchSync。
type Latest struct {
	ID     int64
	Status job.Status
}

// LatestUpdate 回傳最近一次的 update，沒有時回傳 core.ErrNotFound。
func LatestUpdate(ctx context.Context, conn store.Conn, projectID int64) (Latest, error) {
	r, err := db.New(conn).LatestProjectUpdate(ctx, db.LatestProjectUpdateParams{ProjectID: projectID})
	return Latest{ID: r.ID, Status: job.Status(r.Status)}, notFound(err)
}

// Latest 回傳 project 最近一次的 update，同 LatestUpdate。
func (s *Service) Latest(ctx context.Context, projectID int64) (Latest, error) {
	return LatestUpdate(ctx, s.conn, projectID)
}

// UpdateByID 回傳 update，不存在時回傳 core.ErrNotFound。
func (s *Service) UpdateByID(ctx context.Context, id int64) (Update, error) {
	j, err := job.Get(ctx, s.conn, id)
	if err != nil {
		return Update{}, err
	}
	return updateOf(ctx, s.conn, j)
}

// DependOnUpdate 讓還沒啟動的工作 jobID 等待 project 的 update，在啟動工作的交易中呼叫。scm_update_on_launch 沒有設定，或
// 最近一次的 update 成功且還沒超過 scm_update_cache_timeout 時不需要等待；沒有可以等待的 update 時啟動新的，啟動者是 actor。
func (s *Service) DependOnUpdate(ctx context.Context, tx pgx.Tx, actor *int64, projectID, jobID int64) error {
	p, err := lock(ctx, tx, projectID)
	if err != nil || !p.SCMUpdateOnLaunch {
		return err
	}
	last, err := db.New(tx).LatestProjectUpdate(ctx, db.LatestProjectUpdateParams{
		ProjectID: projectID, CacheSeconds: float64(p.SCMUpdateCacheTimeout),
	})
	status := job.Status(last.Status)
	switch {
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return err
	case err == nil && !status.Done():
		return job.DependOn(ctx, tx, jobID, last.ID)
	case err == nil && status == job.Successful && last.Fresh:
		return nil
	}
	u, err := launch(ctx, tx, actor, p, LaunchDependency, nil)
	if err != nil {
		return err
	}
	return job.DependOn(ctx, tx, jobID, u.ID)
}

// LockUpdate 在交易 tx 中鎖住 update，給之後的 CancelUpdate 或 DeleteUpdate 使用。不存在時回傳 core.ErrNotFound。
func (s *Service) LockUpdate(ctx context.Context, tx pgx.Tx, id int64) (Update, error) {
	j, err := job.Lock(ctx, tx, id)
	if err != nil {
		return Update{}, err
	}
	return updateOf(ctx, tx, j)
}

// CancelUpdate 要求取消 u 並記錄，行為同 job.Cancel。
func (s *Service) CancelUpdate(ctx context.Context, tx pgx.Tx, actor *int64, u Update) error {
	j, err := job.Cancel(ctx, tx, u.ID)
	if err != nil || u.CancelFlag {
		return err
	}
	next := u
	next.Job = j
	return recordUpdate(ctx, tx, actor, audit.Update, u, updateAudit.Diff(u, next))
}

// DeleteUpdate 刪除 u 的紀錄，還沒結束時回傳 *core.ActiveJobsError。project 目前的內容不受影響。
func (s *Service) DeleteUpdate(ctx context.Context, tx pgx.Tx, actor *int64, u Update) error {
	if err := job.Delete(ctx, tx, u.Job); err != nil {
		return err
	}
	return recordUpdate(ctx, tx, actor, audit.Delete, u, updateAudit.Values(u))
}

// recordUpdate 記錄使用者對 update 的操作，看得到 project 就看得到它。
func recordUpdate(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, u Update, changes audit.Changes) error {
	p, err := db.New(tx).GetProjectName(ctx, u.ProjectID)
	if err != nil {
		return err
	}
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeProjectUpdate, ID: u.ID, Name: u.Name},
		Related: &audit.Object{Type: audit.TypeProject, ID: u.ProjectID, Name: p.Name}, Organizations: []int64{p.OrganizationID}, Changes: changes,
	})
}

// Result 是成功的 update 的結果。
type Result struct {
	Revision, Requirements string // 快照的識別，見 snapshot.Key
	Playbooks              []string
}

// SaveResult 在結束工作的交易 tx 中寫入 u 的結果，project 從這時開始使用新的內容（u.Sync 時不改變 project）。
func SaveResult(ctx context.Context, tx pgx.Tx, u Update, r Result) error {
	q := db.New(tx)
	if err := q.SaveProjectUpdateResult(ctx, db.SaveProjectUpdateResultParams{
		ID: u.ID, ScmRevision: r.Revision, Requirements: r.Requirements,
	}); err != nil || u.Sync {
		return err
	}
	if r.Playbooks == nil {
		r.Playbooks = []string{}
	}
	return q.SaveProjectResult(ctx, db.SaveProjectResultParams{
		ID: u.ProjectID, ScmRevision: r.Revision, Requirements: r.Requirements, PlaybookFiles: r.Playbooks,
	})
}
