package jobtemplate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// Prompts 是啟動時提供、與 job template 不同的值，nil 表示沒有提供。不含密碼。
type Prompts struct {
	ExtraVars     map[string]any `json:"extra_vars,omitempty"`
	InventoryID   *int64         `json:"inventory,omitempty"`
	EnvironmentID *int64         `json:"execution_environment,omitempty"`
	// Credentials 在啟動的請求中是完整的清單；存放的是 job template 之外的。
	Credentials []int64 `json:"credentials,omitempty"`
	SCMBranch   *string `json:"scm_branch,omitempty"`
	Limit       *string `json:"limit,omitempty"`
	JobTags     *string `json:"job_tags,omitempty"`
	SkipTags    *string `json:"skip_tags,omitempty"`
	JobType     *string `json:"job_type,omitempty"`
	Verbosity   *int32  `json:"verbosity,omitempty"`
	DiffMode    *bool   `json:"diff_mode,omitempty"`
	Forks       *int32  `json:"forks,omitempty"`
	Timeout     *int32  `json:"timeout,omitempty"`
}

// Job 是一次執行，Options 已經加上啟動時提供的值。
type Job struct {
	job.Job
	TemplateID *int64
	Options
	Prompts     Prompts
	Credentials []int64
	// CredentialCount 是啟動時的 credential 數，比 Credentials 多時表示有 credential 已被刪除。
	CredentialCount int32
	// ProjectSync 為 true 時只能使用 ProjectUpdateID 的內容。
	ProjectUpdateID *int64
	ProjectSync     bool
	// SCMRevision 是使用的 commit，開始執行之後才有。
	SCMRevision string
	// Artifacts 是 set_stats 的內容（JSON 物件）。
	Artifacts json.RawMessage
}

const jobColumns = "{t}.id, {t}.job_template_id, {t}.job_type, {t}.inventory_id, {t}.project_id, {t}.project_update_id, {t}.project_sync, " +
	"{t}.playbook, {t}.scm_branch, {t}.requested_environment_id, {t}.forks, {t}.host_limit, {t}.verbosity, {t}.extra_vars, {t}.job_tags, " +
	"{t}.skip_tags, {t}.start_at_task, {t}.force_handlers, {t}.become_enabled, {t}.diff_mode, {t}.allow_simultaneous, {t}.timeout, " +
	"{t}.prompts, {t}.credential_count, {t}.scm_revision, {t}.artifacts"

// ListJobs 回傳符合查詢（以 JobSchema 組成）的一頁 job。
func (s *Service) ListJobs(ctx context.Context, q *query.Query, limit, offset int) ([]Job, error) {
	return listJobs(ctx, s.conn, q, limit, offset)
}

// CountJobs 回傳符合查詢的 job 數。
func (s *Service) CountJobs(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

func listJobs(ctx context.Context, conn store.Conn, q *query.Query, limit, offset int) ([]Job, error) {
	rows, err := store.List[db.Job](ctx, conn, q, jobColumns, limit, offset)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	jobs, err := job.ByID(ctx, conn, ids)
	if err != nil {
		return nil, err
	}
	creds, err := db.New(conn).ListJobCredentials(ctx, ids)
	if err != nil {
		return nil, err
	}
	byJob := map[int64][]int64{}
	for _, c := range creds {
		byJob[c.JobID] = append(byJob[c.JobID], c.CredentialID)
	}
	out := make([]Job, 0, len(rows))
	for _, r := range rows {
		j, ok := jobs[r.ID]
		if !ok { // 查詢期間可能被刪除
			continue
		}
		v := Job{
			Job: j, TemplateID: r.JobTemplateID, Credentials: byJob[r.ID], CredentialCount: r.CredentialCount,
			ProjectUpdateID: r.ProjectUpdateID, ProjectSync: r.ProjectSync, SCMRevision: r.ScmRevision, Artifacts: r.Artifacts,
			Options: Options{
				JobType: r.JobType, InventoryID: r.InventoryID, ProjectID: r.ProjectID, Playbook: r.Playbook, SCMBranch: r.ScmBranch,
				EnvironmentID: r.RequestedEnvironmentID, Forks: r.Forks, Limit: r.HostLimit, Verbosity: r.Verbosity, ExtraVars: r.ExtraVars,
				JobTags: r.JobTags, SkipTags: r.SkipTags, StartAtTask: r.StartAtTask, ForceHandlers: r.ForceHandlers,
				BecomeEnabled: r.BecomeEnabled, DiffMode: r.DiffMode, AllowSimultaneous: r.AllowSimultaneous, Timeout: r.Timeout,
			},
		}
		d := json.NewDecoder(bytes.NewReader(r.Prompts))
		d.UseNumber() // 變數中的數字保持原樣
		if err := d.Decode(&v.Prompts); err != nil {
			return nil, fmt.Errorf("job %d has invalid prompts", r.ID)
		}
		out = append(out, v)
	}
	return out, nil
}

// GetJob 回傳 job，不存在時是 core.ErrNotFound。
func (s *Service) GetJob(ctx context.Context, id int64) (Job, error) { return getJob(ctx, s.conn, id) }

func getJob(ctx context.Context, conn store.Conn, id int64) (Job, error) {
	q := query.New(JobSchema)
	q.And(JobSchema.Eq("id", id))
	items, err := listJobs(ctx, conn, q, 1, 0)
	if err == nil && len(items) == 0 {
		err = core.ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	return items[0], nil
}

var jobAudit = audit.Define(audit.TypeJob, []audit.Field[Job]{
	{Name: "name", Get: func(j Job) any { return j.Name }},
	{Name: "launch_type", Get: func(j Job) any { return j.LaunchType }},
	{Name: "job_type", Get: func(j Job) any { return j.JobType }},
	{Name: "inventory", Get: func(j Job) any { return j.InventoryID }},
	{Name: "project", Get: func(j Job) any { return j.ProjectID }},
	{Name: "playbook", Get: func(j Job) any { return j.Playbook }},
	{Name: "scm_branch", Get: func(j Job) any { return j.Options.SCMBranch }},
	{Name: "limit", Get: func(j Job) any { return j.Options.Limit }},
	{Name: "credentials", Get: func(j Job) any { return j.Credentials }},
	{Name: "prompts", Get: func(j Job) any { // extra_vars 常被用來傳遞密碼，另外只記錄有提供
		p := j.Prompts
		p.ExtraVars = nil
		return p
	}},
	{Name: "cancel_flag", Get: func(j Job) any { return j.CancelFlag }},
}, "extra_vars")

func jobValues(j Job) audit.Changes {
	if len(j.Prompts.ExtraVars) > 0 {
		return jobAudit.Values(j, "extra_vars")
	}
	return jobAudit.Values(j)
}

func recordJob(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, j Job, changes audit.Changes) error {
	e := audit.Entry{Operation: op, Object: audit.Object{Type: audit.TypeJob, ID: j.ID, Name: j.Name}, Changes: changes}
	if j.OrganizationID != nil {
		e.Organizations = []int64{*j.OrganizationID}
	}
	if j.TemplateID != nil {
		e.Related = &audit.Object{Type: audit.TypeJobTemplate, ID: *j.TemplateID, Name: j.Name}
	}
	return audit.Record(ctx, tx, actor, e)
}

// LockJob 在交易 tx 中鎖住 job，給之後的 CancelJob 或 DeleteJob 使用。不存在時回傳 core.ErrNotFound。
func (s *Service) LockJob(ctx context.Context, tx pgx.Tx, id int64) (Job, error) {
	if _, err := job.Lock(ctx, tx, id); err != nil {
		return Job{}, err
	}
	return getJob(ctx, tx, id)
}

// CancelJob 要求取消 j 並記錄，行為同 job.Cancel。只給它使用的 update 也一起取消。
func (s *Service) CancelJob(ctx context.Context, tx pgx.Tx, actor *int64, j Job) error {
	next, err := job.Cancel(ctx, tx, j.ID)
	if err != nil || j.CancelFlag {
		return err
	}
	if j.ProjectSync && j.ProjectUpdateID != nil {
		if u, err := job.Get(ctx, tx, *j.ProjectUpdateID); err == nil && !u.Status.Done() {
			if _, err := job.Cancel(ctx, tx, u.ID); err != nil {
				return err
			}
		}
	}
	after := j
	after.Job = next
	return recordJob(ctx, tx, actor, audit.Update, j, jobAudit.Diff(j, after))
}

// DeleteJob 刪除 j 的紀錄，還沒結束時回傳 *core.ActiveJobsError。
func (s *Service) DeleteJob(ctx context.Context, tx pgx.Tx, actor *int64, j Job) error {
	if err := job.Delete(ctx, tx, j.Job); err != nil {
		return err
	}
	return recordJob(ctx, tx, actor, audit.Delete, j, jobValues(j))
}

// HostCounts 是 job 有結果的 host 數，以及其中失敗或連不到的。
type HostCounts struct{ All, Failed int64 }

// JobHosts 回傳 job 的 HostCounts。
func (s *Service) JobHosts(ctx context.Context, id int64) (HostCounts, error) {
	r, err := db.New(s.conn).CountJobHosts(ctx, id)
	return HostCounts{r.Total, r.Failed}, err
}

// SetRevision 記下 job 使用的 commit。
func (s *Service) SetRevision(ctx context.Context, id int64, revision string) error {
	return db.New(s.conn).SetJobRevision(ctx, db.SetJobRevisionParams{ID: id, ScmRevision: revision})
}

// Starter 是啟動 job 的使用者，給 playbook 使用。
type Starter = db.GetJobStarterRow

// Starter 回傳啟動 j 的使用者，沒有或已刪除時是 nil。
func (s *Service) Starter(ctx context.Context, j Job) (*Starter, error) {
	if j.CreatedByID == nil {
		return nil, nil //nolint:nilnil // 見上面的說明
	}
	u, err := db.New(s.conn).GetJobStarter(ctx, *j.CreatedByID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // 見上面的說明
	}
	return &u, err
}
