package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/activityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

const jobsPath = "jobs"

// jobItem 是列表中的 job 與它的關聯物件。
type jobItem struct {
	jobtemplate.Job
	jobRefs
	template  *objectSummary
	createdBy *userSummary
	passwords []string        // 重新執行時要輸入的密碼
	counts    *playbookCounts // 只有詳細頁
}

// envID 是實際使用的 execution environment，還沒決定時是指定的。
func envID(j jobtemplate.Job) *int64 {
	if j.ExecutionEnvironmentID != nil {
		return j.ExecutionEnvironmentID
	}
	return j.EnvironmentID
}

// jobJSON 是 AWX JobSerializer 的欄位與順序，最後三個只在詳細頁。
type jobJSON struct {
	ID                 int64        `json:"id"`
	Type               string       `json:"type"`
	URL                string       `json:"url"`
	Related            links        `json:"related"`
	SummaryFields      jobSummaries `json:"summary_fields"`
	Created            time.Time    `json:"created"`
	Modified           time.Time    `json:"modified"`
	Name               string       `json:"name"`
	Description        string       `json:"description"`
	UnifiedJobTemplate *int64       `json:"unified_job_template"`
	unifiedJobJSON
	jobOptionsJSON
	JobTemplate            *int64   `json:"job_template"`
	PasswordsNeededToStart []string `json:"passwords_needed_to_start"`
	AllowSimultaneous      bool     `json:"allow_simultaneous"`
	Artifacts              any      `json:"artifacts"`
	SCMRevision            string   `json:"scm_revision"`
	InstanceGroup          *int64   `json:"instance_group"`
	DiffMode               bool     `json:"diff_mode"`
	JobSliceNumber         int      `json:"job_slice_number"`
	JobSliceCount          int      `json:"job_slice_count"`
	WebhookService         string   `json:"webhook_service"`
	WebhookCredential      *int64   `json:"webhook_credential"`
	WebhookGUID            string   `json:"webhook_guid"`
	*jobDetailJSON
}

type jobDetailJSON struct {
	HostStatusCounts json.RawMessage `json:"host_status_counts"`
	PlaybookCounts   *playbookCounts `json:"playbook_counts"`
	CustomVirtualenv *string         `json:"custom_virtualenv"`
}

type jobSummaries struct {
	Organization         *orgSummary      `json:"organization,omitempty"`
	Inventory            *parentSummary   `json:"inventory,omitempty"`
	ExecutionEnvironment *environmentRef  `json:"execution_environment,omitempty"`
	Project              *projectRef      `json:"project,omitempty"`
	JobTemplate          *objectSummary   `json:"job_template,omitempty"`
	UnifiedJobTemplate   *templateSummary `json:"unified_job_template,omitempty"`
	CreatedBy            *userSummary     `json:"created_by,omitempty"`
	Credentials          []jobCredential  `json:"credentials"`
}

func jobFields() []render.Field {
	ro := readOnlyField
	fields := unifiedJobFields("job", "Job", [][2]any{{jobtemplate.LaunchManual, "Manual"}, {jobtemplate.LaunchRelaunch, "Relaunch"}})
	for _, f := range jobOptionFields() {
		f.Info.ReadOnly, f.Info.Required, f.Info.HasDefault = true, false, false
		fields = append(fields, f)
	}
	return append(fields,
		ro("job_template", "id", "Job template", "", true),
		ro("passwords_needed_to_start", "field", "Passwords needed to start", "", false),
		ro("allow_simultaneous", "boolean", "Allow simultaneous", "", true),
		ro("artifacts", "field", "Artifacts", "", false),
		ro("scm_revision", "string", "SCM Revision", "The SCM Revision from the Project used for this job, if available", true),
		ro("instance_group", "id", "Instance group", "Not supported.", false),
		ro("diff_mode", "boolean", "Diff mode", "If enabled, textual changes made to any templated files on the host are shown in the standard output", true),
		ro("job_slice_number", "integer", "Job slice number", "Not supported.", false),
		ro("job_slice_count", "integer", "Job slice count", "Not supported.", false),
		ro("webhook_service", "string", "Webhook service", "Not supported.", false),
		ro("webhook_credential", "id", "Webhook credential", "Not supported.", false),
		ro("webhook_guid", "string", "Webhook guid", "Not supported.", false),
		ro("host_status_counts", "field", "Host status counts", "Playbook stats from the Ansible playbook_on_stats event.", false),
		ro("playbook_counts", "field", "Playbook counts", "A count of all plays and tasks for the job run.", false),
		ro("custom_virtualenv", "string", "Custom virtualenv", "Not supported.", false),
	)
}

func (s *Server) jobs() *resource.Resource[jobItem] {
	return &resource.Resource[jobItem]{
		ListName: "Job List", DetailName: "Job Detail", Path: jobsPath,
		Schema: jobtemplate.JobSchema,
		Fields: jobFields(),
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]jobItem, error) {
			return s.listJobs(ctx, q, true, limit, offset)
		},
		ListPage: func(r *http.Request, q *query.Query, limit, offset int) ([]jobItem, error) {
			return s.listJobs(r.Context(), q, false, limit, offset)
		},
		Count: s.JobTemplates.CountJobs,
		// 看得到 job template 就看得到 job，job template 刪除之後由組織層級的權限決定。
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.VisibleThroughOrParent(ctx, currentUser(ctx), rbac.ViewJobTemplate, "job_template_id",
				func(t string) string { return t + "j.organization_id" })
		},
		ID:     func(j jobItem) int64 { return j.ID },
		Render: func(c *resource.Context, j jobItem) any { return newJobJSON(c, j, c.Detail) },
		Delete: func(ctx context.Context, j jobItem) error {
			return s.withJob(ctx, j.Job, func(ctx context.Context, rb *rbac.Service, actor identity.User, j jobtemplate.Job) error {
				return requireJob(ctx, rb, actor, rbac.DeleteJobTemplate, j)
			}, s.JobTemplates.DeleteJob)
		},
	}
}

// listJobs 的 detail 為 true 時另外計算 play 與 task 的數量。
func (s *Server) listJobs(ctx context.Context, q *query.Query, detail bool, limit, offset int) ([]jobItem, error) {
	items, err := s.JobTemplates.ListJobs(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) { return items[i].CreatedByID, nil })
	if err != nil {
		return nil, err
	}
	refIDs := make([]jobRefIDs, len(items))
	var credIDs, templateIDs []int64
	for i, j := range items {
		refIDs[i] = jobRefIDs{j.OrganizationID, j.InventoryID, j.ProjectID, envID(j), j.Credentials}
		credIDs = append(credIDs, j.Credentials...)
		if j.TemplateID != nil {
			templateIDs = append(templateIDs, *j.TemplateID)
		}
	}
	refs, err := s.jobRefs(ctx, refIDs)
	if err != nil {
		return nil, err
	}
	needed, err := s.JobTemplates.PasswordsNeeded(ctx, credIDs)
	if err != nil {
		return nil, err
	}
	templates, err := s.JobTemplates.ByID(ctx, templateIDs)
	if err != nil {
		return nil, err
	}
	out := make([]jobItem, len(items))
	for i, j := range items {
		names := map[int64][]string{}
		for _, id := range j.Credentials {
			names[id] = needed[id]
		}
		out[i] = jobItem{Job: j, jobRefs: refs[i], createdBy: cs[i].CreatedBy, passwords: passwordNames(names)}
		if j.TemplateID != nil {
			if t, ok := templates[*j.TemplateID]; ok {
				out[i].template = &objectSummary{t.ID, t.Name, t.Description}
			}
		}
		if !detail {
			continue
		}
		if out[i].counts, err = s.playbookCounts(ctx, j.Job); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// displayArtifacts 回傳 set_stats 的內容，以 no_log 執行時不輸出，同 AWX。
func displayArtifacts(raw json.RawMessage) any {
	var v struct {
		NoLog any `json:"_ansible_no_log"`
	}
	if json.Unmarshal(raw, &v) != nil || v.NoLog != nil && v.NoLog != false {
		return "$hidden due to Ansible no_log flag$"
	}
	return raw
}

// newJobJSON 的 full 為 false 時省略列表沒有的欄位。
func newJobJSON(c *resource.Context, j jobItem, full bool) jobJSON {
	var rel links
	ref := func(name, path string, id *int64) {
		if id != nil {
			rel = append(rel, link{name, c.URL(path, *id)})
		}
	}
	env := envID(j.Job)
	ref("created_by", "users", j.CreatedByID)
	ref("unified_job_template", templatesPath, j.TemplateID)
	rel = append(rel, sub(c, jobsPath, j.ID, "stdout")...)
	ref("execution_environment", eePath, env)
	ref("inventory", "inventories", j.InventoryID)
	ref("project", "projects", j.ProjectID)
	ref("organization", "organizations", j.OrganizationID)
	rel = append(rel, sub(c, jobsPath, j.ID, "credentials", "job_events", "job_host_summaries", "activity_stream")...)
	ref("job_template", templatesPath, j.TemplateID)
	rel = append(rel, sub(c, jobsPath, j.ID, "cancel")...)
	ref("project_update", "project_updates", j.ProjectUpdateID)
	rel = append(rel, sub(c, jobsPath, j.ID, "relaunch")...)

	out := jobJSON{
		ID: j.ID, Type: string(job.TypeJob), URL: c.URL(jobsPath, j.ID), Related: rel,
		SummaryFields: jobSummaries{
			Organization: j.org, Inventory: j.inventory, ExecutionEnvironment: j.env, Project: j.project, JobTemplate: j.template,
			CreatedBy: j.createdBy, Credentials: j.creds,
		},
		Created: j.Created, Modified: j.Modified, Name: j.Name, Description: j.Description,
		UnifiedJobTemplate: j.TemplateID,
		unifiedJobJSON:     newUnifiedJobJSON(c, j.Job.Job, j.createdBy, env, full),
		jobOptionsJSON:     newJobOptionsJSON(j.Options, j.OrganizationID),
		JobTemplate:        j.TemplateID, PasswordsNeededToStart: j.passwords, AllowSimultaneous: j.AllowSimultaneous,
		Artifacts: displayArtifacts(j.Artifacts), SCMRevision: j.SCMRevision, DiffMode: j.DiffMode, JobSliceCount: 1,
	}
	if j.template != nil {
		out.SummaryFields.UnifiedJobTemplate = &templateSummary{*j.template, job.TypeJob}
	}
	if full {
		out.jobDetailJSON = &jobDetailJSON{HostStatusCounts: j.HostStatusCounts, PlaybookCounts: j.counts}
	}
	return out
}

// requireJob 檢查 actor 對 job 有 job template 的 perm；job template 已經刪除時看組織層級的（ADR 0053）。
func requireJob(ctx context.Context, rb *rbac.Service, actor identity.User, perm string, j jobtemplate.Job) error {
	if j.TemplateID != nil {
		return requireAs(ctx, rb, actor, perm, rbac.TypeJobTemplate, *j.TemplateID)
	}
	return allowed(rb.HasOnParent(ctx, actor, perm, j.OrganizationID))
}

// withJob 在交易中鎖住 job，以 check 確認 actor 的權限後執行 fn。
func (s *Server) withJob(ctx context.Context, j jobtemplate.Job, check func(ctx context.Context, rb *rbac.Service, actor identity.User, j jobtemplate.Job) error,
	fn func(ctx context.Context, tx pgx.Tx, actor *int64, j jobtemplate.Job) error,
) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := check(ctx, rb, currentUser(ctx), j); err != nil {
		return err
	}
	var locked jobtemplate.Job
	return s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.JobTemplates.LockJob(ctx, tx, j.ID)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := check(ctx, rb, actor, locked); err != nil {
				return err
			}
			return fn(ctx, tx, &actor.ID, locked)
		})
}

// cancelJob 是 POST jobs/<id>/cancel/：啟動它的人或能修改 job template 的人可以取消，已經結束時回 405。
func (s *Server) cancelJob(ctx context.Context, _ *resource.Context, j jobItem) (*resource.Accepted, error) {
	err := s.withJob(ctx, j.Job, func(ctx context.Context, rb *rbac.Service, actor identity.User, j jobtemplate.Job) error {
		if j.CreatedByID != nil && *j.CreatedByID == actor.ID {
			return nil
		}
		return requireJob(ctx, rb, actor, rbac.ChangeJobTemplate, j)
	}, s.JobTemplates.CancelJob)
	if errors.Is(err, job.ErrState) {
		err = resource.ErrMethodNotAllowed
	}
	return &resource.Accepted{}, err
}

// relaunchInfo 是 GET jobs/<id>/relaunch/。
func (s *Server) relaunchInfo(r *http.Request, j jobItem) (any, error) {
	out := struct {
		Passwords   []string `json:"passwords_needed_to_start"`
		RetryCounts any      `json:"retry_counts"`
	}{j.passwords, "Relaunch by host status not available until job finishes running."}
	if j.Status.Done() {
		n, err := s.JobTemplates.JobHosts(r.Context(), j.ID)
		if err != nil {
			return nil, err
		}
		out.RetryCounts = struct {
			All    int64 `json:"all"`
			Failed int64 `json:"failed"`
		}{n.All, n.Failed}
	}
	return out, nil
}

// relaunchJob 是 POST jobs/<id>/relaunch/。
func (s *Server) relaunchJob(ctx context.Context, c *resource.Context, j jobItem, p *resource.Payload) (*resource.Accepted, error) {
	if err := requireJob(ctx, s.RBAC, currentUser(ctx), rbac.ExecuteJobTemplate, j.Job); err != nil {
		return nil, err
	}
	passwords, err := launchPasswords(p)
	if err != nil {
		return nil, err
	}
	failed := false
	if v, ok := p.NullableString("hosts", resource.StringField{}); ok && v != nil {
		switch *v {
		case "all":
		case "failed":
			failed = true
		default:
			p.AddError("hosts", `"`+*v+`" is not a valid choice.`)
		}
	}
	if err := p.Err(); err != nil {
		return nil, err
	}
	_, id, err := s.startJob(ctx, passwords, func(ctx context.Context, tx pgx.Tx) (*jobtemplate.Launch, error) {
		return s.JobTemplates.PrepareRelaunch(ctx, tx, j.Job, failed)
	}, &j.Job)
	if err != nil {
		return nil, err
	}
	return s.launchedJob(ctx, c, id, nil)
}

func (s *Server) registerJobs(mux *http.ServeMux, prefix string, jobs *resource.Resource[jobItem], parents jobParents, activity *resource.Resource[activityapi.Entry]) {
	resource.Register(mux, s.api, prefix, jobs)
	events, results := registerJobOutput(s, mux, prefix, jobOutput[jobItem]{
		Type: job.TypeJob, Name: "Job", Parent: jobs, Job: func(j jobItem) job.Job { return j.Job.Job },
	})
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[jobItem]{
		Name: "Job Cancel", Parent: jobs, Path: "cancel", Post: s.cancelJob,
		Get: func(_ *http.Request, j jobItem) (any, error) {
			return map[string]bool{"can_cancel": !j.Status.Done()}, nil
		},
	})
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[jobItem]{
		Name: "Job Relaunch", Parent: jobs, Path: "relaunch", Get: s.relaunchInfo, Launch: s.relaunchJob,
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[jobItem, cred]{
		Name: "Job Credentials List", Parent: jobs, Child: parents.creds, Path: "credentials",
		Filter: func(j jobItem) query.Cond { return jobtemplate.JobCredentials(j.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[jobItem, activityapi.Entry]{
		Name: "Job Activity Stream List", Parent: jobs, Child: activity, Path: "activity_stream",
		Filter: func(j jobItem) query.Cond { return audit.ObjectIs(audit.TypeJob, j.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[host, event]{
		Name: "Host Job Events List", Parent: parents.hosts, Child: events, Path: "job_events", Limit: true,
		Filter: func(h host) query.Cond { return job.HostEvents(h.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[group, event]{
		Name: "Group Job Events List", Parent: parents.groups, Child: events, Path: "job_events", Limit: true,
		Filter: func(g group) query.Cond { return job.GroupEvents(g.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[host, hostResult]{
		Name: "Host Job Host Summaries List", Parent: parents.hosts, Child: results, Path: "job_host_summaries",
		Filter: func(h host) query.Cond { return job.HostResults(h.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[group, hostResult]{
		Name: "Group Job Host Summaries List", Parent: parents.groups, Child: results, Path: "job_host_summaries",
		Filter: func(g group) query.Cond { return job.GroupResults(g.ID) },
	})
}
