package controller

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/activityapi"
	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

const (
	templatesPath  = "job_templates"
	msgUnsupported = "This field is not supported."
)

// jobTemplate 是列表中的 job template 與它的關聯物件。
type jobTemplate struct {
	jobtemplate.WithJobs
	identityapi.Common
	jobRefs
	resolved      *environmentRef // 只有詳細頁
	current, last *job.Job
	recent        []jobtemplate.RecentJob
}

func (t jobTemplate) status() string {
	switch {
	case t.current != nil:
		return string(t.current.Status)
	case t.last != nil:
		return string(t.last.Status)
	}
	return jobtemplate.NeverUpdated
}

// jobRefs 是 job template 與 job 共同的關聯物件。
type jobRefs struct {
	org       *orgSummary
	inventory *parentSummary
	project   *projectRef
	// projectOrg 與 projectEnv 是 project 的組織與預設的 execution environment。
	projectOrg, projectEnv *int64
	env                    *environmentRef
	creds                  []jobCredential
}

// jobCredential 是 summary_fields 中的 credentials，欄位同 AWX。
type jobCredential struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Kind        string `json:"kind"`
	Cloud       bool   `json:"cloud"`
}

// jobRefIDs 是要查詢的關聯物件。
type jobRefIDs struct {
	org, inventory, project, env *int64
	creds                        []int64
}

// jobRefs 查詢 items 的關聯物件，結果的順序相同。
func (s *Server) jobRefs(ctx context.Context, items []jobRefIDs) ([]jobRefs, error) {
	var orgIDs, invIDs, projectIDs, envIDs, credIDs []int64
	add := func(ids *[]int64, id *int64) {
		if id != nil {
			*ids = append(*ids, *id)
		}
	}
	for _, x := range items {
		add(&orgIDs, x.org)
		add(&invIDs, x.inventory)
		add(&projectIDs, x.project)
		add(&envIDs, x.env)
		credIDs = append(credIDs, x.creds...)
	}
	orgs, err := s.ops.Organizations(ctx, orgIDs)
	if err != nil {
		return nil, err
	}
	invs := map[int64]*parentSummary{}
	if len(invIDs) > 0 {
		q := query.New(inventory.Schema)
		q.And(identityapi.IDIn(invIDs))
		found, err := s.Inventories.List(ctx, q, -1, 0)
		if err != nil {
			return nil, err
		}
		for _, i := range found {
			invs[i.ID] = summarizeInventory(i)
		}
	}
	projects, err := s.projectsByID(ctx, projectIDs)
	if err != nil {
		return nil, err
	}
	envs, err := s.environmentRefs(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	creds, err := s.credentialRefs(ctx, credIDs)
	if err != nil {
		return nil, err
	}
	out := make([]jobRefs, len(items))
	for i, x := range items {
		r := &out[i]
		r.creds = []jobCredential{}
		if x.org != nil {
			if o, ok := orgs[*x.org]; ok {
				r.org = &orgSummary{ID: o.ID, Name: o.Name, Description: o.Description}
			}
		}
		if x.inventory != nil {
			r.inventory = invs[*x.inventory]
		}
		if x.project != nil {
			if p, ok := projects[*x.project]; ok {
				r.project = &projectRef{objectSummary{p.ID, p.Name, p.Description}, p.status(), p.SCMType, p.AllowOverride}
				r.projectOrg, r.projectEnv = &p.OrganizationID, p.DefaultEnvironmentID
			}
		}
		if x.env != nil {
			r.env = envs[*x.env]
		}
		for _, id := range x.creds {
			if c := creds[id]; c != nil {
				r.creds = append(r.creds, jobCredential{c.ID, c.Name, c.Description, c.Kind, c.Cloud})
			}
		}
	}
	return out, nil
}

// jobOptionsJSON 是 AWX JobOptionsSerializer 的欄位，job template 與 job 都有。
type jobOptionsJSON struct {
	JobType       string `json:"job_type"`
	Inventory     *int64 `json:"inventory"`
	Project       *int64 `json:"project"`
	Playbook      string `json:"playbook"`
	SCMBranch     string `json:"scm_branch"`
	Forks         int32  `json:"forks"`
	Limit         string `json:"limit"`
	Verbosity     int32  `json:"verbosity"`
	ExtraVars     string `json:"extra_vars"`
	JobTags       string `json:"job_tags"`
	ForceHandlers bool   `json:"force_handlers"`
	SkipTags      string `json:"skip_tags"`
	StartAtTask   string `json:"start_at_task"`
	Timeout       int32  `json:"timeout"`
	UseFactCache  bool   `json:"use_fact_cache"`
	Organization  *int64 `json:"organization"`
}

func newJobOptionsJSON(o jobtemplate.Options, org *int64) jobOptionsJSON {
	out := jobOptionsJSON{
		JobType: o.JobType, Inventory: o.InventoryID, Project: o.ProjectID, Playbook: o.Playbook, SCMBranch: o.SCMBranch,
		Forks: o.Forks, Limit: o.Limit, Verbosity: o.Verbosity, ExtraVars: o.ExtraVars, JobTags: o.JobTags,
		ForceHandlers: o.ForceHandlers, SkipTags: o.SkipTags, StartAtTask: o.StartAtTask, Timeout: o.Timeout, Organization: org,
	}
	if o.ProjectID == nil {
		out.Playbook = "" // 同 AWX
	}
	return out
}

// askJSON 是啟動時可以提供哪些欄位，還沒有支援的一律是 false。
type askJSON struct {
	SCMBranch            bool `json:"ask_scm_branch_on_launch"`
	DiffMode             bool `json:"ask_diff_mode_on_launch"`
	Variables            bool `json:"ask_variables_on_launch"`
	Limit                bool `json:"ask_limit_on_launch"`
	Tags                 bool `json:"ask_tags_on_launch"`
	SkipTags             bool `json:"ask_skip_tags_on_launch"`
	JobType              bool `json:"ask_job_type_on_launch"`
	Verbosity            bool `json:"ask_verbosity_on_launch"`
	Inventory            bool `json:"ask_inventory_on_launch"`
	Credential           bool `json:"ask_credential_on_launch"`
	ExecutionEnvironment bool `json:"ask_execution_environment_on_launch"`
	Labels               bool `json:"ask_labels_on_launch"`
	Forks                bool `json:"ask_forks_on_launch"`
	JobSliceCount        bool `json:"ask_job_slice_count_on_launch"`
	Timeout              bool `json:"ask_timeout_on_launch"`
	InstanceGroups       bool `json:"ask_instance_groups_on_launch"`
}

func newAskJSON(a jobtemplate.Ask) askJSON {
	return askJSON{
		SCMBranch: a.SCMBranch, DiffMode: a.DiffMode, Variables: a.Variables, Limit: a.Limit, Tags: a.Tags, SkipTags: a.SkipTags,
		JobType: a.JobType, Verbosity: a.Verbosity, Inventory: a.Inventory, Credential: a.Credential,
		ExecutionEnvironment: a.ExecutionEnvironment, Forks: a.Forks, Timeout: a.Timeout,
	}
}

// jobTemplateJSON 是 AWX JobTemplateSerializer 的欄位與順序。
type jobTemplateJSON struct {
	ID            int64              `json:"id"`
	Type          string             `json:"type"`
	URL           string             `json:"url"`
	Related       links              `json:"related"`
	SummaryFields jobTemplateSummary `json:"summary_fields"`
	Created       time.Time          `json:"created"`
	Modified      time.Time          `json:"modified"`
	Name          string             `json:"name"`
	Description   string             `json:"description"`
	jobOptionsJSON
	LastJobRun           *time.Time `json:"last_job_run"`
	LastJobFailed        bool       `json:"last_job_failed"`
	NextJobRun           *time.Time `json:"next_job_run"`
	Status               string     `json:"status"`
	ExecutionEnvironment *int64     `json:"execution_environment"`
	HostConfigKey        string     `json:"host_config_key"`
	askJSON
	SurveyEnabled                bool    `json:"survey_enabled"`
	BecomeEnabled                bool    `json:"become_enabled"`
	DiffMode                     bool    `json:"diff_mode"`
	AllowSimultaneous            bool    `json:"allow_simultaneous"`
	CustomVirtualenv             *string `json:"custom_virtualenv"`
	JobSliceCount                int     `json:"job_slice_count"`
	WebhookService               string  `json:"webhook_service"`
	WebhookCredential            *int64  `json:"webhook_credential"`
	PreventInstanceGroupFallback bool    `json:"prevent_instance_group_fallback"`
}

type jobTemplateSummary struct {
	Organization         *orgSummary     `json:"organization,omitempty"`
	Inventory            *parentSummary  `json:"inventory,omitempty"`
	Project              *projectRef     `json:"project,omitempty"`
	ExecutionEnvironment *environmentRef `json:"execution_environment,omitempty"`
	LastJob              *lastJobSummary `json:"last_job,omitempty"`
	LastUpdate           *updateSummary  `json:"last_update,omitempty"`
	CreatedBy            *userSummary    `json:"created_by,omitempty"`
	ModifiedBy           *userSummary    `json:"modified_by,omitempty"`
	ResolvedEnvironment  *environmentRef `json:"resolved_environment,omitempty"`
	RecentJobs           []recentJob     `json:"recent_jobs"`
	Credentials          []jobCredential `json:"credentials"`
}

type recentJob struct {
	ID         int64      `json:"id"`
	Status     job.Status `json:"status"`
	Finished   *time.Time `json:"finished"`
	CanceledOn *time.Time `json:"canceled_on"`
	Type       job.Type   `json:"type"`
}

var (
	jobTypeChoices   = [][2]any{{jobtemplate.TypeRun, "Run"}, {jobtemplate.TypeCheck, "Check"}}
	verbosityChoices = [][2]any{
		{0, "0 (Normal)"}, {1, "1 (Verbose)"}, {2, "2 (More Verbose)"}, {3, "3 (Debug)"}, {4, "4 (Connection Debug)"}, {5, "5 (WinRM Debug)"},
	}
)

func flagField(name, label, help string) render.Field {
	return field(name, render.FieldInfo{Type: "boolean", Label: label, HelpText: help, Filterable: new(true), HasDefault: true, Default: false})
}

// jobOptionFields 是 jobOptionsJSON 的 OPTIONS 資訊。
func jobOptionFields() []render.Field {
	text := func(name, label, help string, limit int) render.Field {
		f := field(name, render.FieldInfo{Type: "string", Label: label, HelpText: help, Filterable: new(true), HasDefault: true, Default: ""})
		if limit > 0 {
			f.Info.MaxLength = &limit
		}
		return f
	}
	ref := func(name, label, help string) render.Field {
		return field(name, render.FieldInfo{Type: "id", Label: label, HelpText: help, Filterable: new(true), HasDefault: true})
	}
	facts := flagField("use_fact_cache", "Use fact cache", "Not supported. Accepted for compatibility only when it is false.")
	facts.Info.Filterable = new(false)
	return []render.Field{
		field("job_type", render.FieldInfo{
			Type: "choice", Label: "Job type", Filterable: new(true), HasDefault: true, Default: jobtemplate.TypeRun, Choices: jobTypeChoices,
		}),
		ref("inventory", "Inventory", ""),
		ref("project", "Project", ""),
		text("playbook", "Playbook", "", jobtemplate.MaxPlaybook),
		text("scm_branch", "Scm branch", "Branch to use in job run. Project default used if blank. Only allowed if project allow_override field is set to true.",
			jobtemplate.MaxBranch),
		intField("forks", "Forks", ""),
		text("limit", "Limit", "", 0),
		field("verbosity", render.FieldInfo{
			Type: "choice", Label: "Verbosity", Filterable: new(true), HasDefault: true, Default: 0, Choices: verbosityChoices,
		}),
		text("extra_vars", "Extra vars", "", 0),
		text("job_tags", "Job tags", "", 0),
		flagField("force_handlers", "Force handlers", ""),
		text("skip_tags", "Skip tags", "", jobtemplate.MaxTags),
		text("start_at_task", "Start at task", "", jobtemplate.MaxTags),
		intField("timeout", "Timeout", "The amount of time (in seconds) to run before the task is canceled."),
		facts,
		readOnlyField("organization", "id", "Organization", "The organization used to determine access to this template.", true),
	}
}

func jobTemplateFields() []render.Field {
	status := readOnlyField("status", "choice", "Status", "", true)
	status.Info.Choices = append([][2]any{{jobtemplate.NeverUpdated, "Never Updated"}}, jobStatusChoices...)
	fields := append(commonFields("job template", "Job Template", true), nameField("job template"), descriptionField("job template"))
	fields = append(fields, jobOptionFields()...)
	fields = append(fields,
		readOnlyField("last_job_run", "datetime", "Last job run", "", true),
		readOnlyField("last_job_failed", "boolean", "Last job failed", "", true),
		readOnlyField("next_job_run", "datetime", "Next job run", "", false),
		status,
		field("execution_environment", render.FieldInfo{
			Type: "id", Label: "Execution environment", HelpText: "The container image to be used for execution.", Filterable: new(true), HasDefault: true,
		}),
	)
	unsupported := func(f render.Field) render.Field {
		f.Info.Filterable, f.Info.HelpText = new(false), "Not supported. Accepted for compatibility only with the default value."
		return f
	}
	text := func(name, label string) render.Field {
		return unsupported(field(name, render.FieldInfo{Type: "string", Label: label, HasDefault: true, Default: ""}))
	}
	fields = append(fields, text("host_config_key", "Host config key"))
	for _, f := range [][2]string{
		{"scm_branch", "Ask scm branch on launch"}, {"diff_mode", "Ask diff mode on launch"}, {"variables", "Ask variables on launch"},
		{"limit", "Ask limit on launch"}, {"tags", "Ask tags on launch"}, {"skip_tags", "Ask skip tags on launch"},
		{"job_type", "Ask job type on launch"}, {"verbosity", "Ask verbosity on launch"}, {"inventory", "Ask inventory on launch"},
		{"credential", "Ask credential on launch"}, {"execution_environment", "Ask execution environment on launch"},
		{"labels", "Ask labels on launch"}, {"forks", "Ask forks on launch"}, {"job_slice_count", "Ask job slice count on launch"},
		{"timeout", "Ask timeout on launch"}, {"instance_groups", "Ask instance groups on launch"},
	} {
		x := flagField("ask_"+f[0]+"_on_launch", f[1], "")
		if slices.Contains(unsupportedFlags, x.Name) {
			x = unsupported(x)
		}
		fields = append(fields, x)
	}
	slices := intField("job_slice_count", "Job slice count", "")
	slices.Info.Default = 1
	return append(fields,
		unsupported(flagField("survey_enabled", "Survey enabled", "")),
		flagField("become_enabled", "Become enabled", ""),
		flagField("diff_mode", "Diff mode", "If enabled, textual changes made to any templated files on the host are shown in the standard output"),
		flagField("allow_simultaneous", "Allow simultaneous", ""),
		readOnlyField("custom_virtualenv", "string", "Custom virtualenv", "Not supported.", false),
		unsupported(slices),
		text("webhook_service", "Webhook service"),
		unsupported(field("webhook_credential", render.FieldInfo{Type: "id", Label: "Webhook credential", HasDefault: true})),
		unsupported(flagField("prevent_instance_group_fallback", "Prevent instance group fallback", "")),
	)
}

func (s *Server) jobTemplates() *resource.Resource[jobTemplate] {
	return &resource.Resource[jobTemplate]{
		ListName: "Job Template List", DetailName: "Job Template Detail", Path: templatesPath,
		Schema:   jobtemplate.Schema,
		Fields:   jobTemplateFields(),
		NamedURL: [][]string{{"name"}, {"organization__name"}},
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]jobTemplate, error) {
			return s.listJobTemplates(ctx, q, true, limit, offset)
		},
		ListPage: func(r *http.Request, q *query.Query, limit, offset int) ([]jobTemplate, error) {
			return s.listJobTemplates(r.Context(), q, false, limit, offset)
		},
		Count: s.JobTemplates.Count,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.Visible(ctx, currentUser(ctx), rbac.ViewJobTemplate)
		},
		ID:     func(t jobTemplate) int64 { return t.ID },
		Render: renderJobTemplate,
		Create: s.createJobTemplate,
		Update: s.updateJobTemplate,
		Delete: func(ctx context.Context, t jobTemplate) error {
			return s.withTemplate(ctx, t.ID, rbac.DeleteJobTemplate, nil, nil, s.JobTemplates.Delete)
		},
		CanCreate: func(ctx context.Context) (bool, error) {
			return s.RBAC.HasAnywhere(ctx, currentUser(ctx), rbac.UseProject)
		},
		CanUpdate: s.canChangeTemplate,
	}
}

func (s *Server) canChangeTemplate(ctx context.Context, t jobTemplate) (bool, error) {
	return s.RBAC.Has(ctx, currentUser(ctx), rbac.ChangeJobTemplate, &rbac.Object{Type: rbac.TypeJobTemplate, ID: t.ID})
}

// listJobTemplates 的 detail 為 true 時另外查詢實際使用的 execution environment。
func (s *Server) listJobTemplates(ctx context.Context, q *query.Query, detail bool, limit, offset int) ([]jobTemplate, error) {
	items, err := s.JobTemplates.List(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(items))
	var jobIDs []int64
	for i, t := range items {
		ids[i] = t.ID
		for _, id := range []*int64{t.CurrentJobID, t.LastJobID} {
			if id != nil {
				jobIDs = append(jobIDs, *id)
			}
		}
	}
	creds, err := s.JobTemplates.Credentials(ctx, ids)
	if err != nil {
		return nil, err
	}
	refIDs := make([]jobRefIDs, len(items))
	for i, t := range items {
		refIDs[i] = jobRefIDs{&t.OrganizationID, t.InventoryID, t.ProjectID, t.EnvironmentID, creds[t.ID]}
	}
	refs, err := s.jobRefs(ctx, refIDs)
	if err != nil {
		return nil, err
	}
	recent, err := s.JobTemplates.RecentJobs(ctx, ids)
	if err != nil {
		return nil, err
	}
	jobs, err := job.ByID(ctx, s.DB, jobIDs)
	if err != nil {
		return nil, err
	}
	find := func(id *int64) *job.Job {
		if id != nil {
			if j, ok := jobs[*id]; ok {
				return &j
			}
		}
		return nil
	}
	out := make([]jobTemplate, len(items))
	for i, t := range items {
		out[i] = jobTemplate{
			WithJobs: t, Common: cs[i], jobRefs: refs[i], current: find(t.CurrentJobID), last: find(t.LastJobID), recent: recent[t.ID],
		}
		if !detail {
			continue
		}
		e, err := s.Environments.Resolve(ctx, executionenv.Sources{
			Environments: []*int64{t.EnvironmentID, refs[i].projectEnv}, Organizations: []*int64{&t.OrganizationID},
		})
		if _, ok := errors.AsType[*executionenv.UnavailableError](err); ok {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[i].resolved = newEnvironmentRef(e)
	}
	return out, nil
}

func renderJobTemplate(c *resource.Context, t jobTemplate) any {
	var orgName []string
	if t.org != nil {
		orgName = []string{t.org.Name}
	}
	rel := related(c, templatesPath, resource.NamedURL([]string{t.Name}, orgName), t.CreatedByID, t.ModifiedByID)
	ref := func(name, path string, id *int64) {
		if id != nil {
			rel = append(rel, link{name, c.URL(path, *id)})
		}
	}
	ref("inventory", "inventories", t.InventoryID)
	ref("project", "projects", t.ProjectID)
	ref("organization", "organizations", &t.OrganizationID)
	rel = append(rel, sub(c, templatesPath, t.ID, "credentials")...)
	ref("current_job", "jobs", t.CurrentJobID)
	ref("last_job", "jobs", t.LastJobID)
	ref("execution_environment", eePath, t.EnvironmentID)
	rel = append(rel, sub(c, templatesPath, t.ID, "jobs", "activity_stream", "launch")...)

	recent := make([]recentJob, len(t.recent))
	for i, j := range t.recent {
		recent[i] = recentJob{j.ID, j.Status, j.Finished, j.CanceledOn, job.TypeJob}
	}
	out := jobTemplateJSON{
		ID: t.ID, Type: "job_template", URL: c.URL(templatesPath, t.ID), Related: rel,
		SummaryFields: jobTemplateSummary{
			Organization: t.org, Inventory: t.inventory, Project: t.project, ExecutionEnvironment: t.env, LastUpdate: summarizeUpdate(t.last),
			CreatedBy: t.CreatedBy, ModifiedBy: t.ModifiedBy, ResolvedEnvironment: t.resolved, RecentJobs: recent, Credentials: t.creds,
		},
		Created: t.Created, Modified: t.Modified, Name: t.Name, Description: t.Description,
		jobOptionsJSON: newJobOptionsJSON(t.Options, &t.OrganizationID), Status: t.status(), ExecutionEnvironment: t.EnvironmentID,
		askJSON: newAskJSON(t.Ask), BecomeEnabled: t.BecomeEnabled, DiffMode: t.Options.DiffMode, AllowSimultaneous: t.AllowSimultaneous,
		JobSliceCount: 1,
	}
	if l := t.last; l != nil {
		out.LastJobRun, out.LastJobFailed = l.Finished, l.Failed
		out.SummaryFields.LastJob = &lastJobSummary{
			objectSummary: objectSummary{l.ID, l.Name, l.Description}, Finished: l.Finished, Status: l.Status, Failed: l.Failed, CanceledOn: l.CanceledOn,
		}
	}
	return out
}

// unsupportedFlags 是還沒有支援的布林欄位，只接受 false（ADR 0053）。
var unsupportedFlags = []string{
	"survey_enabled", "use_fact_cache", "ask_job_slice_count_on_launch", "ask_instance_groups_on_launch", "ask_labels_on_launch",
	"prevent_instance_group_fallback",
}

// rejectUnsupported 拒絕還沒有支援的功能，避免以為有生效。
func rejectUnsupported(p *resource.Payload) {
	for _, name := range unsupportedFlags {
		if v, ok := p.Bool(name, resource.BoolField{NullAsFalse: true}); ok && v {
			p.AddError(name, msgUnsupported)
		}
	}
	for _, name := range []string{"webhook_service", "host_config_key", "custom_virtualenv"} {
		if v, ok := p.String(name, resource.StringField{AllowBlank: true, NullAsEmpty: true}); ok && v != "" {
			p.AddError(name, msgUnsupported)
		}
	}
	if v, ok := rawValue(p, "webhook_credential"); ok && v != nil {
		p.AddError("webhook_credential", msgUnsupported)
	}
	if v, ok := p.Int("job_slice_count", resource.IntField{Min: new(int64(0))}); ok && v > 1 {
		p.AddError("job_slice_count", msgUnsupported)
	}
}

// int32Input 取出不小於 low 的整數，建立與 PUT 時沒有送出則是 0。
func int32Input(p *resource.Payload, name string, low int64) *int32 {
	if v, ok := p.Int(name, resource.IntField{Min: &low, Max: new(int64(math.MaxInt32))}); ok {
		return new(int32(v)) //nolint:gosec // G115：上面限制了範圍
	}
	if !p.Partial && !p.Has(name) {
		return new(int32(0))
	}
	return nil
}

// jobTemplateInput 取出請求中的欄位。cur 是目前的內容，建立時是 nil。PUT 沒有送出的 inventory、project、playbook 與
// execution_environment 保留原本的值（ADR 0053）。
func (s *Server) jobTemplateInput(ctx context.Context, p *resource.Payload, cur *jobtemplate.Template) (jobtemplate.Changes, error) {
	var ch jobtemplate.Changes
	if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: maxResourceName, NullAsEmpty: true}); ok {
		ch.Name = &v
	}
	ch.Description = textInput(p, "description", 0)
	rejectUnsupported(p)

	o, a := &ch.Options, &ch.Ask
	if v, ok := p.String("job_type", resource.StringField{}); ok {
		o.JobType = &v
	} else if !p.Partial && !p.Has("job_type") {
		o.JobType = new(jobtemplate.TypeRun)
	}
	if cur == nil || p.Has("playbook") {
		o.Playbook = textInput(p, "playbook", jobtemplate.MaxPlaybook)
	}
	o.SCMBranch, o.Limit, o.ExtraVars = textInput(p, "scm_branch", jobtemplate.MaxBranch), textInput(p, "limit", 0), textInput(p, "extra_vars", 0)
	o.JobTags, o.SkipTags = textInput(p, "job_tags", 0), textInput(p, "skip_tags", jobtemplate.MaxTags)
	o.StartAtTask = textInput(p, "start_at_task", jobtemplate.MaxTags)
	o.Forks, o.Verbosity, o.Timeout = int32Input(p, "forks", 0), int32Input(p, "verbosity", 0), int32Input(p, "timeout", math.MinInt32)
	for name, dst := range map[string]**bool{
		"force_handlers": &o.ForceHandlers, "become_enabled": &o.BecomeEnabled, "diff_mode": &o.DiffMode, "allow_simultaneous": &o.AllowSimultaneous,
		"ask_scm_branch_on_launch": &a.SCMBranch, "ask_diff_mode_on_launch": &a.DiffMode, "ask_variables_on_launch": &a.Variables,
		"ask_limit_on_launch": &a.Limit, "ask_tags_on_launch": &a.Tags, "ask_skip_tags_on_launch": &a.SkipTags,
		"ask_job_type_on_launch": &a.JobType, "ask_verbosity_on_launch": &a.Verbosity, "ask_inventory_on_launch": &a.Inventory,
		"ask_credential_on_launch": &a.Credential, "ask_execution_environment_on_launch": &a.ExecutionEnvironment,
		"ask_forks_on_launch": &a.Forks, "ask_timeout_on_launch": &a.Timeout,
	} {
		*dst = boolInput(p, name, false)
	}

	var was jobtemplate.Options
	if cur != nil {
		was = cur.Options
	}
	for _, f := range []struct {
		name, typ string
		cur       *int64
		dst       ***int64
	}{
		{"inventory", rbac.TypeInventory, was.InventoryID, &o.InventoryID},
		{"project", rbac.TypeProject, was.ProjectID, &o.ProjectID},
		{"execution_environment", rbac.TypeExecutionEnvironment, was.EnvironmentID, &o.EnvironmentID},
	} {
		id, ok, err := s.visibleRef(ctx, p, f.name, f.typ, resource.RefField{AllowNull: true}, f.cur)
		if err != nil {
			return ch, err
		}
		if ok {
			*f.dst = &id
		}
	}
	return ch, p.Err()
}

// requireTemplateContent 檢查 actor 能使用 o 的 project、inventory 與 credentials。
func requireTemplateContent(ctx context.Context, rb *rbac.Service, actor identity.User, o jobtemplate.Options, credentials []int64) error {
	if o.ProjectID != nil {
		if err := requireAs(ctx, rb, actor, rbac.UseProject, rbac.TypeProject, *o.ProjectID); err != nil {
			return err
		}
	}
	return requireTemplateUse(ctx, rb, actor, o.InventoryID, credentials)
}

func (s *Server) createJobTemplate(ctx context.Context, p *resource.Payload) (jobTemplate, error) {
	if err := s.checkRelated(ctx, p, "project", "Project", rbac.TypeProject, rbac.UseProject); err != nil {
		return jobTemplate{}, err
	}
	if p.Has("inventory") {
		if err := s.checkRelated(ctx, p, "inventory", "Inventory", rbac.TypeInventory, rbac.UseInventory); err != nil {
			return jobTemplate{}, err
		}
	}
	ch, err := s.jobTemplateInput(ctx, p, nil)
	if err != nil {
		return jobTemplate{}, err
	}
	next := ch.Apply(jobtemplate.Template{})
	if next.ProjectID == nil {
		return jobTemplate{}, resource.FieldError("project", "This field is required.")
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return jobTemplate{}, err
	}
	var created jobtemplate.Template
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			_, err := s.JobTemplates.Hold(ctx, tx, next.Options)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := requireTemplateContent(ctx, rb, actor, next.Options, nil); err != nil {
				return err
			}
			var err error
			if created, err = s.JobTemplates.Create(ctx, tx, &actor.ID, next); err != nil {
				return err
			}
			return grantCreator(ctx, rb, actor, created.ID)
		})
	if err != nil {
		return jobTemplate{}, err
	}
	return reload(ctx, s.jobTemplates(), created.ID)
}

// grantCreator 在建立者不能管理新的 job template 時（例如只有 use_project），指派 JobTemplate Admin。
func grantCreator(ctx context.Context, rb *rbac.Service, actor identity.User, id int64) error {
	ok, err := rb.Has(ctx, actor, rbac.ChangeJobTemplate, &rbac.Object{Type: rbac.TypeJobTemplate, ID: id})
	if err != nil || ok {
		return err
	}
	rd, err := rb.GetRoleDefinitionByName(ctx, rbac.JobTemplateAdmin)
	if err != nil {
		return errors.New("managed role " + rbac.JobTemplateAdmin + ": " + err.Error()) // 不保留 core.ErrNotFound，避免回 404
	}
	_, err = rb.AssignUser(ctx, &actor.ID, rd.ID, actor.ID, &id)
	return err
}

// withTemplate 在交易中鎖住 job template，確認 actor 有 perm 後執行 fn。ch 是 fn 要套用的變更，hold 在鎖住它之前執行，
// 都可以是 nil。
func (s *Server) withTemplate(ctx context.Context, id int64, perm string, ch *jobtemplate.Changes, hold func(ctx context.Context, tx pgx.Tx) error,
	fn func(ctx context.Context, tx pgx.Tx, actor *int64, t jobtemplate.Template) error,
) error {
	return s.withTemplateAs(ctx, id, perm, ch, hold, func(ctx context.Context, tx pgx.Tx, _ *rbac.Service, actor identity.User, t jobtemplate.Template) error {
		return fn(ctx, tx, &actor.ID, t)
	})
}

// withTemplateAs 同 withTemplate，fn 另外檢查其他物件的權限。
func (s *Server) withTemplateAs(ctx context.Context, id int64, perm string, ch *jobtemplate.Changes, hold func(ctx context.Context, tx pgx.Tx) error,
	fn func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User, t jobtemplate.Template) error,
) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := requireAs(ctx, rb, currentUser(ctx), perm, rbac.TypeJobTemplate, id); err != nil {
		return err
	}
	if ch == nil {
		ch = &jobtemplate.Changes{}
	}
	var locked jobtemplate.Template
	return s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			if hold != nil {
				if err := hold(ctx, tx); err != nil {
					return err
				}
			}
			var err error
			locked, err = s.JobTemplates.Lock(ctx, tx, id, *ch)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := requireAs(ctx, rb, actor, perm, rbac.TypeJobTemplate, id); err != nil {
				return err
			}
			return fn(ctx, tx, rb, actor, locked)
		})
}

// updateJobTemplate 修改 job template。需要 change_job_template；修改會影響執行內容的欄位時，另外需要修改前後使用的
// project、inventory 與每個 credential 的使用權限（ADR 0053）。
func (s *Server) updateJobTemplate(ctx context.Context, cur jobTemplate, p *resource.Payload) (jobTemplate, error) {
	if err := s.require(ctx, rbac.ChangeJobTemplate, rbac.TypeJobTemplate, cur.ID); err != nil {
		return jobTemplate{}, err
	}
	ch, err := s.jobTemplateInput(ctx, p, &cur.Template)
	if err != nil {
		return jobTemplate{}, err
	}
	err = s.withTemplateAs(ctx, cur.ID, rbac.ChangeJobTemplate, &ch, nil,
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User, cur jobtemplate.Template) error {
			if next := ch.Apply(cur); !jobtemplate.Harmless(cur, next) {
				creds, err := s.JobTemplates.LockedCredentials(ctx, tx, cur)
				if err != nil {
					return err
				}
				if err := requireTemplateContent(ctx, rb, actor, cur.Options, creds); err != nil {
					return err
				}
				if err := requireTemplateContent(ctx, rb, actor, next.Options, nil); err != nil {
					return err
				}
			}
			_, err := s.JobTemplates.Update(ctx, tx, &actor.ID, cur, ch)
			return err
		})
	if err != nil {
		return jobTemplate{}, err
	}
	return reload(ctx, s.jobTemplates(), cur.ID)
}

// addTemplateCredential 把 credential 加入 job template，需要它的使用權限。
func (s *Server) addTemplateCredential(ctx context.Context, t jobTemplate, c cred) error {
	return s.withTemplateAs(ctx, t.ID, rbac.ChangeJobTemplate, nil,
		func(ctx context.Context, tx pgx.Tx) error { return s.JobTemplates.HoldCredentials(ctx, tx, "id", c.ID) },
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User, t jobtemplate.Template) error {
			if err := requireAs(ctx, rb, actor, rbac.UseCredential, rbac.TypeCredential, c.ID); err != nil {
				return err
			}
			return s.JobTemplates.AddCredential(ctx, tx, &actor.ID, t, c.ID)
		})
}

func (s *Server) removeTemplateCredential(ctx context.Context, t jobTemplate, id int64) error {
	return s.withTemplate(ctx, t.ID, rbac.ChangeJobTemplate, nil, nil, func(ctx context.Context, tx pgx.Tx, actor *int64, t jobtemplate.Template) error {
		return s.JobTemplates.RemoveCredential(ctx, tx, actor, t, id)
	})
}

// jobParents 是其他資源中有 job template 或 job 的子端點的。
type jobParents struct {
	orgs   *resource.Resource[organization]
	creds  *resource.Resource[cred]
	invs   *resource.Resource[inv]
	hosts  *resource.Resource[host]
	groups *resource.Resource[group]
}

// registerJobTemplates 掛上 job_templates/、jobs/ 與它們的子端點（ADR 0053）。
func (s *Server) registerJobTemplates(mux *http.ServeMux, prefix string, parents jobParents, activity *resource.Resource[activityapi.Entry]) {
	templates, jobs := s.jobTemplates(), s.jobs()
	resource.Register(mux, s.api, prefix, templates)
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[jobTemplate]{
		Name: "Job Template Launch", Parent: templates, Path: "launch", Get: s.launchInfo, Launch: s.launchJob,
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[jobTemplate, cred]{
		Name: "Job Template Credentials List", Parent: templates, Child: parents.creds, Path: "credentials",
		Filter:    func(t jobTemplate) query.Cond { return jobtemplate.TemplateCredentials(t.ID) },
		Associate: s.addTemplateCredential, DisassociateID: s.removeTemplateCredential, CanCreate: s.canChangeTemplate,
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[jobTemplate, jobItem]{
		Name: "Job Template Jobs List", Parent: templates, Child: jobs, Path: "jobs",
		Filter: func(t jobTemplate) query.Cond { return jobtemplate.JobSchema.Eq("job_template", t.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[jobTemplate, activityapi.Entry]{
		Name: "Job Template Activity Stream List", Parent: templates, Child: activity, Path: "activity_stream",
		Filter: func(t jobTemplate) query.Cond { return audit.ObjectIs(audit.TypeJobTemplate, t.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[organization, jobTemplate]{
		Name: "Organization Job Templates List", Parent: parents.orgs, Child: templates, Path: templatesPath,
		Filter: func(o organization) query.Cond { return jobtemplate.Schema.Eq("organization", o.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[inv, jobTemplate]{
		Name: "Inventory Job Templates List", Parent: parents.invs, Child: templates, Path: templatesPath,
		Filter: func(i inv) query.Cond { return jobtemplate.Schema.Eq("inventory", i.ID) },
	})
	s.registerJobs(mux, prefix, jobs, parents, activity)
}
