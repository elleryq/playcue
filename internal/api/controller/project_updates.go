package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// projUpdate 是列表中的 project update 與它的關聯物件。
type projUpdate struct {
	project.Update
	project   proj
	org       *orgSummary
	cred      *credentialRef
	env       *environmentRef
	createdBy *userSummary
	counts    *playbookCounts // 只有詳細頁
}

// jobStatusChoices 是工作的狀態，標籤同 AWX。
var jobStatusChoices = [][2]any{
	{job.New, "New"}, {job.Pending, "Pending"}, {job.Waiting, "Waiting"}, {job.Running, "Running"},
	{job.Successful, "Successful"}, {job.Failed, "Failed"}, {job.Error, "Error"}, {job.Canceled, "Canceled"},
}

// unifiedJobJSON 是 AWX UnifiedJobSerializer 在 unified_job_template 之後的欄位與順序，指標加上 omitempty 的欄位不在列表中。
type unifiedJobJSON struct {
	LaunchType              string          `json:"launch_type"`
	Status                  job.Status      `json:"status"`
	ExecutionEnvironment    *int64          `json:"execution_environment"`
	Failed                  bool            `json:"failed"`
	Started                 *time.Time      `json:"started"`
	Finished                *time.Time      `json:"finished"`
	CanceledOn              *time.Time      `json:"canceled_on"`
	Elapsed                 float64         `json:"elapsed"`
	JobArgs                 *string         `json:"job_args,omitempty"`
	JobCwd                  *string         `json:"job_cwd,omitempty"`
	JobEnv                  json.RawMessage `json:"job_env,omitempty"`
	JobExplanation          string          `json:"job_explanation"`
	ExecutionNode           string          `json:"execution_node"`
	ResultTraceback         *string         `json:"result_traceback,omitempty"`
	EventProcessingFinished *bool           `json:"event_processing_finished,omitempty"`
	LaunchedBy              launchedBy      `json:"launched_by"`
	WorkUnitID              *string         `json:"work_unit_id"`
}

// launchedBy 是啟動工作的使用者，系統啟動的或使用者已經刪除時是 {}。
type launchedBy struct {
	ID   int64  `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
	URL  string `json:"url,omitempty"`
}

// projectUpdateJSON 是 AWX ProjectUpdateSerializer 的欄位與順序，最後兩個只在詳細頁。
type projectUpdateJSON struct {
	ID                 int64           `json:"id"`
	Type               string          `json:"type"`
	URL                string          `json:"url"`
	Related            links           `json:"related"`
	SummaryFields      updateSummaries `json:"summary_fields"`
	Created            time.Time       `json:"created"`
	Modified           time.Time       `json:"modified"`
	Name               string          `json:"name"`
	Description        string          `json:"description"`
	UnifiedJobTemplate int64           `json:"unified_job_template"`
	unifiedJobJSON
	projectOptions
	Project          int64            `json:"project"`
	JobType          string           `json:"job_type"`
	JobTags          string           `json:"job_tags"`
	HostStatusCounts *json.RawMessage `json:"host_status_counts,omitempty"`
	PlaybookCounts   *playbookCounts  `json:"playbook_counts,omitempty"`
}

type playbookCounts struct {
	Plays int64 `json:"play_count"`
	Tasks int64 `json:"task_count"`
}

type updateSummaries struct {
	Organization         *orgSummary      `json:"organization,omitempty"`
	ExecutionEnvironment *environmentRef  `json:"execution_environment,omitempty"`
	Project              *projectRef      `json:"project,omitempty"`
	Credential           *credentialRef   `json:"credential,omitempty"`
	UnifiedJobTemplate   *templateSummary `json:"unified_job_template,omitempty"`
	CreatedBy            *userSummary     `json:"created_by,omitempty"`
}

// projectRef 是其他資源的 summary_fields 中的 project。
type projectRef struct {
	objectSummary
	Status        string `json:"status"`
	SCMType       string `json:"scm_type"`
	AllowOverride bool   `json:"allow_override"`
}

// templateSummary 是工作的 summary_fields 中的 unified_job_template。
type templateSummary struct {
	objectSummary
	UnifiedJobType job.Type `json:"unified_job_type"`
}

// unifiedJobFields 是工作共同欄位的 OPTIONS 資訊；typ 與 title 是類型的名稱，launchTypes 是 launch_type 的值。
func unifiedJobFields(typ, title string, launchTypes [][2]any) []render.Field {
	ro := readOnlyField
	launch := ro("launch_type", "choice", "Launch type", "", true)
	launch.Info.Choices = launchTypes
	status := ro("status", "choice", "Status", "", true)
	status.Info.Choices = jobStatusChoices
	return append(commonFields(typ, title, true),
		ro("name", "string", "Name", "Name of this "+typ+".", true),
		ro("description", "string", "Description", "Optional description of this "+typ+".", true),
		ro("unified_job_template", "id", "Unified job template", "", true),
		launch,
		status,
		ro("execution_environment", "id", "Execution environment", "The container image to be used for execution.", true),
		ro("failed", "boolean", "Failed", "", true),
		ro("started", "datetime", "Started", "The date and time the job was queued for starting.", true),
		ro("finished", "datetime", "Finished", "The date and time the job finished execution.", true),
		ro("canceled_on", "datetime", "Canceled on", "The date and time when the cancel request was sent.", true),
		ro("elapsed", "decimal", "Elapsed", "Elapsed time in seconds that the job ran.", false),
		ro("job_args", "string", "Job args", "", false),
		ro("job_cwd", "string", "Job cwd", "", false),
		ro("job_env", "json", "job_env", "", false),
		ro("job_explanation", "string", "Job explanation", "A status field to indicate the state of the job if it wasn't able to run and capture stdout", true),
		ro("execution_node", "string", "Execution node", "The node the job executed on.", true),
		ro("result_traceback", "string", "Result traceback", "", false),
		ro("event_processing_finished", "boolean", "Event processing finished",
			"Indicates whether all of the events generated by this unified job have been saved to the database.", false),
		ro("launched_by", "field", "Launched by", "", false),
		ro("work_unit_id", "string", "Work unit id", "The Receptor work unit ID associated with this job.", true),
	)
}

func projectUpdateFields() []render.Field {
	ro := readOnlyField
	fields := unifiedJobFields("project update", "Project Update",
		[][2]any{{project.LaunchManual, "Manual"}, {project.LaunchDependency, "Dependency"}, {project.LaunchSync, "Sync"}})
	for _, f := range projectOptionFields() {
		f.Info.ReadOnly, f.Info.Required, f.Info.HasDefault = true, false, false
		switch f.Name {
		case "scm_clean", "scm_delete_on_update": // 沒有篩選的欄位
			f.Info.Filterable = new(false)
		}
		fields = append(fields, f)
	}
	jobType := ro("job_type", "choice", "Job type", "", false)
	jobType.Info.Choices = [][2]any{{"run", "Run"}, {"check", "Check"}}
	return append(fields,
		ro("project", "id", "Project", "", true),
		jobType,
		ro("job_tags", "string", "Job tags", "Parts of the project update playbook that will be run.", false),
		ro("host_status_counts", "field", "Host status counts", "Playbook stats from the Ansible playbook_on_stats event.", false),
		ro("playbook_counts", "field", "Playbook counts", "A count of all plays and tasks for the job run.", false),
	)
}

func (s *Server) projectUpdates() *resource.Resource[projUpdate] {
	return &resource.Resource[projUpdate]{
		ListName: "Project Update List", DetailName: "Project Update Detail", Path: "project_updates",
		Schema: project.UpdateSchema,
		Fields: projectUpdateFields(),
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]projUpdate, error) {
			return s.listUpdates(ctx, q, true, limit, offset)
		},
		ListPage: func(r *http.Request, q *query.Query, limit, offset int) ([]projUpdate, error) {
			return s.listUpdates(r.Context(), q, false, limit, offset)
		},
		Count: s.count,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.VisibleThrough(ctx, currentUser(ctx), rbac.ViewProject, "project_id")
		},
		ID:     func(u projUpdate) int64 { return u.ID },
		Render: renderProjectUpdate,
		Delete: s.deleteUpdate,
	}
}

// listUpdates 的 detail 為 true 時另外計算 play 與 task 的數量。
func (s *Server) listUpdates(ctx context.Context, q *query.Query, detail bool, limit, offset int) ([]projUpdate, error) {
	items, err := s.Projects.ListUpdates(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) { return items[i].CreatedByID, nil })
	if err != nil {
		return nil, err
	}
	var projectIDs, orgIDs, credIDs, envIDs []int64
	for _, u := range items {
		projectIDs = append(projectIDs, u.ProjectID)
		if u.OrganizationID != nil {
			orgIDs = append(orgIDs, *u.OrganizationID)
		}
		if u.CredentialID != nil {
			credIDs = append(credIDs, *u.CredentialID)
		}
		if u.ExecutionEnvironmentID != nil {
			envIDs = append(envIDs, *u.ExecutionEnvironmentID)
		}
	}
	projects, err := s.projectsByID(ctx, projectIDs)
	if err != nil {
		return nil, err
	}
	orgs, err := s.ops.Organizations(ctx, orgIDs)
	if err != nil {
		return nil, err
	}
	creds, err := s.credentialRefs(ctx, credIDs)
	if err != nil {
		return nil, err
	}
	envs, err := s.environmentRefs(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	out := make([]projUpdate, len(items))
	for i, u := range items {
		out[i] = projUpdate{Update: u, project: projects[u.ProjectID], createdBy: cs[i].CreatedBy}
		if u.OrganizationID != nil {
			if o, ok := orgs[*u.OrganizationID]; ok {
				out[i].org = &orgSummary{ID: o.ID, Name: o.Name, Description: o.Description}
			}
		}
		if u.CredentialID != nil {
			out[i].cred = creds[*u.CredentialID]
		}
		if u.ExecutionEnvironmentID != nil {
			out[i].env = envs[*u.ExecutionEnvironmentID]
		}
		if !detail {
			continue
		}
		if out[i].counts, err = s.playbookCounts(ctx, u.Job); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// projectsByID 回傳 ids 中存在的 project。
func (s *Server) projectsByID(ctx context.Context, ids []int64) (map[int64]proj, error) {
	out := map[int64]proj{}
	if len(ids) == 0 {
		return out, nil
	}
	q := query.New(project.Schema)
	q.And(identityapi.IDIn(ids))
	list, err := s.listProjects(ctx, q, false, -1, 0)
	for _, p := range list {
		out[p.ID] = p
	}
	return out, err
}

// playbookCounts 計算工作執行的 play 與 task 的數量。
func (s *Server) playbookCounts(ctx context.Context, j job.Job) (*playbookCounts, error) {
	out := &playbookCounts{}
	for name, n := range map[string]*int64{"playbook_on_play_start": &out.Plays, "playbook_on_task_start": &out.Tasks} {
		schema := job.EventSchema(j.Type)
		q := query.New(schema)
		q.And(job.EventsOf(j))
		q.And(schema.Eq("event", name))
		var err error
		if *n, err = s.count(ctx, q); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// newUnifiedJobJSON 的 env 是使用（或指定）的 execution environment。full 為 false 時
// 省略列表沒有的欄位。
func newUnifiedJobJSON(c *resource.Context, j job.Job, by *userSummary, env *int64, full bool) unifiedJobJSON {
	out := unifiedJobJSON{
		LaunchType: j.LaunchType, Status: j.Status, ExecutionEnvironment: env,
		Failed: j.Failed, Started: j.Started, Finished: j.Finished, CanceledOn: j.CanceledOn, Elapsed: j.Elapsed,
		JobExplanation: j.Explanation, ExecutionNode: j.ExecutionNode,
	}
	if j.Started != nil && j.Finished == nil {
		out.Elapsed = max(time.Since(*j.Started).Seconds(), 0)
	}
	if by != nil {
		out.LaunchedBy = launchedBy{by.ID, by.Username, "user", c.URL("users", by.ID)}
	}
	if j.WorkUnitID != "" {
		out.WorkUnitID = &j.WorkUnitID
	}
	if full {
		out.JobArgs, out.JobCwd, out.JobEnv, out.ResultTraceback = &j.Args, &j.Cwd, j.Env, &j.ResultTraceback
		out.EventProcessingFinished = new(j.Status.Done()) // 事件寫完才結束工作（ADR 0049）
	}
	return out
}

func renderProjectUpdate(c *resource.Context, u projUpdate) any {
	out := newProjectUpdateJSON(c, u, c.Detail)
	if c.Detail {
		out.HostStatusCounts, out.PlaybookCounts = &u.HostStatusCounts, u.counts
	}
	return out
}

// newProjectUpdateJSON 的 full 為 false 時省略列表沒有的欄位。
func newProjectUpdateJSON(c *resource.Context, u projUpdate, full bool) projectUpdateJSON {
	projectURL := c.URL("projects", u.ProjectID)
	var rel links
	if u.CreatedByID != nil {
		rel = append(rel, link{"created_by", c.URL("users", *u.CreatedByID)})
	}
	if u.CredentialID != nil {
		rel = append(rel, link{"credential", c.URL("credentials", *u.CredentialID)})
	}
	rel = append(rel, link{"unified_job_template", projectURL}, link{"stdout", c.URL("project_updates", u.ID, "stdout")})
	if u.ExecutionEnvironmentID != nil {
		rel = append(rel, link{"execution_environment", c.URL(eePath, *u.ExecutionEnvironmentID)})
	}
	rel = append(rel, link{"project", projectURL})
	rel = append(rel, sub(c, "project_updates", u.ID, "cancel", "events")...)

	p := objectSummary{u.project.ID, u.project.Name, u.project.Description}
	return projectUpdateJSON{
		ID: u.ID, Type: "project_update", URL: c.URL("project_updates", u.ID), Related: rel,
		SummaryFields: updateSummaries{
			Organization: u.org, ExecutionEnvironment: u.env, Credential: u.cred, CreatedBy: u.createdBy,
			Project:            &projectRef{p, u.project.status(), u.project.SCMType, u.project.AllowOverride},
			UnifiedJobTemplate: &templateSummary{p, job.TypeProjectUpdate},
		},
		Created: u.Created, Modified: u.Modified, Name: u.Name, Description: u.Description,
		UnifiedJobTemplate: u.ProjectID,
		unifiedJobJSON:     newUnifiedJobJSON(c, u.Job, u.createdBy, u.ExecutionEnvironmentID, full),
		projectOptions:     newProjectOptions(u.Settings, u.SCMRevision), Project: u.ProjectID, JobType: "check",
		JobTags: "update_" + u.SCMType + ",install_roles,install_collections",
	}
}

// withUpdate 在交易中鎖住 update，以 check 確認 actor 的權限後執行 fn。
func (s *Server) withUpdate(ctx context.Context, u projUpdate, check func(ctx context.Context, rb *rbac.Service, actor identity.User) error,
	fn func(ctx context.Context, tx pgx.Tx, actor *int64, u project.Update) error,
) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := check(ctx, rb, currentUser(ctx)); err != nil {
		return err
	}
	var locked project.Update
	return s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Projects.LockUpdate(ctx, tx, u.ID)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := check(ctx, rb, actor); err != nil {
				return err
			}
			return fn(ctx, tx, &actor.ID, locked)
		})
}

func (s *Server) deleteUpdate(ctx context.Context, u projUpdate) error {
	return s.withUpdate(ctx, u, func(ctx context.Context, rb *rbac.Service, actor identity.User) error {
		return requireAs(ctx, rb, actor, rbac.DeleteProject, rbac.TypeProject, u.ProjectID)
	}, s.Projects.DeleteUpdate)
}

// cancelUpdate 是 POST project_updates/<id>/cancel/：啟動它的人或能修改 project 的人可以取消，已經結束時回 405。
func (s *Server) cancelUpdate(ctx context.Context, _ *resource.Context, u projUpdate) (*resource.Accepted, error) {
	err := s.withUpdate(ctx, u, func(ctx context.Context, rb *rbac.Service, actor identity.User) error {
		if u.CreatedByID != nil && *u.CreatedByID == actor.ID {
			return nil
		}
		return requireAs(ctx, rb, actor, rbac.ChangeProject, rbac.TypeProject, u.ProjectID)
	}, s.Projects.CancelUpdate)
	if errors.Is(err, job.ErrState) {
		err = resource.ErrMethodNotAllowed
	}
	return &resource.Accepted{}, err
}
