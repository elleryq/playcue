package controller

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/activityapi"
	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// proj 是列表中的 project 與它的關聯物件。
type proj struct {
	project.WithUpdates
	identityapi.Common
	org           *orgSummary
	cred          *credentialRef
	env, resolved *environmentRef
	current, last *job.Job
}

// status 是 project 的狀態：進行中的 update 優先，其次是最近結束的。
func (p proj) status() string {
	switch {
	case p.current != nil:
		return string(p.current.Status)
	case p.last != nil:
		return string(p.last.Status)
	}
	return project.NeverUpdated
}

// projectOptions 是 AWX ProjectOptionsSerializer 的欄位，project 與 project update 都有。
type projectOptions struct {
	LocalPath          string `json:"local_path"`
	SCMType            string `json:"scm_type"`
	SCMURL             string `json:"scm_url"`
	SCMBranch          string `json:"scm_branch"`
	SCMRefspec         string `json:"scm_refspec"`
	SCMClean           bool   `json:"scm_clean"`
	SCMTrackSubmodules bool   `json:"scm_track_submodules"`
	SCMDeleteOnUpdate  bool   `json:"scm_delete_on_update"`
	Credential         *int64 `json:"credential"`
	Timeout            int32  `json:"timeout"`
	SCMRevision        string `json:"scm_revision"`
}

func newProjectOptions(s project.Settings, revision string) projectOptions {
	return projectOptions{
		SCMType: s.SCMType, SCMURL: s.SCMURL, SCMBranch: s.SCMBranch, SCMRefspec: s.SCMRefspec, SCMClean: s.SCMClean,
		SCMDeleteOnUpdate: s.SCMDeleteOnUpdate, Credential: s.CredentialID, Timeout: s.Timeout, SCMRevision: revision,
	}
}

// projectJSON 是 AWX ProjectSerializer 的欄位與順序。
type projectJSON struct {
	ID            int64          `json:"id"`
	Type          string         `json:"type"`
	URL           string         `json:"url"`
	Related       links          `json:"related"`
	SummaryFields projectSummary `json:"summary_fields"`
	Created       time.Time      `json:"created"`
	Modified      time.Time      `json:"modified"`
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	projectOptions
	LastJobRun                    *time.Time `json:"last_job_run"`
	LastJobFailed                 bool       `json:"last_job_failed"`
	NextJobRun                    *time.Time `json:"next_job_run"`
	Status                        string     `json:"status"`
	Organization                  int64      `json:"organization"`
	SCMUpdateOnLaunch             bool       `json:"scm_update_on_launch"`
	SCMUpdateCacheTimeout         int32      `json:"scm_update_cache_timeout"`
	AllowOverride                 bool       `json:"allow_override"`
	CustomVirtualenv              *string    `json:"custom_virtualenv"`
	DefaultEnvironment            *int64     `json:"default_environment"`
	SignatureValidationCredential *int64     `json:"signature_validation_credential"`
	LastUpdateFailed              bool       `json:"last_update_failed"`
	LastUpdated                   *time.Time `json:"last_updated"`
}

type projectSummary struct {
	Organization        *orgSummary     `json:"organization,omitempty"`
	DefaultEnvironment  *environmentRef `json:"default_environment,omitempty"`
	Credential          *credentialRef  `json:"credential,omitempty"`
	LastJob             *lastJobSummary `json:"last_job,omitempty"`
	LastUpdate          *updateSummary  `json:"last_update,omitempty"`
	CurrentUpdate       *updateSummary  `json:"current_update,omitempty"`
	CurrentJob          *updateSummary  `json:"current_job,omitempty"`
	CreatedBy           *userSummary    `json:"created_by,omitempty"`
	ModifiedBy          *userSummary    `json:"modified_by,omitempty"`
	ResolvedEnvironment *environmentRef `json:"resolved_environment,omitempty"`
}

// updateSummary 是 AWX 的 SUMMARIZABLE_FK_FIELDS 中的 last_update、current_update 與 current_job。
type updateSummary struct {
	objectSummary
	Status       job.Status `json:"status"`
	Failed       bool       `json:"failed"`
	LicenseError bool       `json:"license_error"` // Playcue 沒有授權檢查，一律是 false
}

type lastJobSummary struct {
	objectSummary
	Finished     *time.Time `json:"finished,omitempty"`
	Status       job.Status `json:"status"`
	Failed       bool       `json:"failed"`
	LicenseError bool       `json:"license_error"`
	CanceledOn   *time.Time `json:"canceled_on,omitempty"`
}

func summarizeUpdate(j *job.Job) *updateSummary {
	if j == nil {
		return nil
	}
	return &updateSummary{objectSummary: objectSummary{j.ID, j.Name, j.Description}, Status: j.Status, Failed: j.Failed}
}

// projectOptionFields 是 projectOptions 的 OPTIONS 資訊。
func projectOptionFields() []render.Field {
	text := func(name, label, help string, limit int) render.Field {
		return field(name, render.FieldInfo{
			Type: "string", Label: label, HelpText: help, MaxLength: new(limit), Filterable: new(true), HasDefault: true, Default: "",
		})
	}
	flag := func(name, label, help string, filterable bool) render.Field {
		return field(name, render.FieldInfo{Type: "boolean", Label: label, HelpText: help, Filterable: new(filterable), HasDefault: true, Default: false})
	}
	localPath := text("local_path", "Local path", "Not supported. Accepted for compatibility only when it is empty.", 1024)
	localPath.Info.Filterable = new(false)
	url := text("scm_url", "SCM URL", "The location where the project is stored.", project.MaxURL)
	url.Info.Required, url.Info.HasDefault = true, false
	return []render.Field{
		localPath,
		field("scm_type", render.FieldInfo{
			Type: "choice", Required: true, Label: "SCM Type", HelpText: "Specifies the source control system used to store the project.",
			Filterable: new(true), Choices: [][2]any{{project.TypeGit, "Git"}},
		}),
		url,
		text("scm_branch", "SCM Branch", "Specific branch, tag or commit to checkout.", project.MaxBranch),
		text("scm_refspec", "SCM refspec", "For git projects, an additional refspec to fetch.", project.MaxRefspec),
		flag("scm_clean", "Scm clean", "Discard any local changes before syncing the project.", true),
		flag("scm_track_submodules", "Scm track submodules", "Not supported. Accepted for compatibility only when it is false.", false),
		flag("scm_delete_on_update", "Scm delete on update", "Install the requirements of the project again on every update.", true),
		field("credential", render.FieldInfo{Type: "id", Label: "Credential", Filterable: new(true), HasDefault: true}),
		intField("timeout", "Timeout", "The amount of time (in seconds) to run before the task is canceled."),
		readOnlyField("scm_revision", "string", "SCM Revision", "The last revision fetched by a project update", true),
	}
}

func intField(name, label, help string) render.Field {
	return field(name, render.FieldInfo{
		Type: "integer", Label: label, HelpText: help, Filterable: new(true), HasDefault: true, Default: 0,
	})
}

func projectFields() []render.Field {
	statuses := [][2]any{{project.NeverUpdated, "Never Updated"}}
	statuses = append(statuses, jobStatusChoices...)
	status := readOnlyField("status", "choice", "Status", "", true)
	status.Info.Choices = statuses
	fields := append(commonFields("project", "Project", true), nameField("project"), descriptionField("project"))
	fields = append(fields, projectOptionFields()...)
	return append(fields,
		readOnlyField("last_job_run", "datetime", "Last job run", "", true),
		readOnlyField("last_job_failed", "boolean", "Last job failed", "", true),
		readOnlyField("next_job_run", "datetime", "Next job run", "", false),
		status,
		field("organization", render.FieldInfo{
			Type: "id", Required: true, Label: "Organization", HelpText: "The organization used to determine access to this template.", Filterable: new(true),
		}),
		field("scm_update_on_launch", render.FieldInfo{
			Type: "boolean", Label: "Scm update on launch", HelpText: "Update the project when a job is launched that uses the project.",
			Filterable: new(true), HasDefault: true, Default: false,
		}),
		intField("scm_update_cache_timeout", "Scm update cache timeout",
			"The number of seconds after the last project update ran that a new project update will be launched as a job dependency."),
		field("allow_override", render.FieldInfo{
			Type: "boolean", Label: "Allow override", HelpText: "Allow changing the SCM branch or revision in a job template that uses this project.",
			Filterable: new(true), HasDefault: true, Default: false,
		}),
		readOnlyField("custom_virtualenv", "string", "Custom virtualenv", "Not supported.", false),
		field("default_environment", render.FieldInfo{
			Type: "id", Label: "Default environment", HelpText: "The default execution environment for jobs run using this project.",
			Filterable: new(true), HasDefault: true,
		}),
		readOnlyField("signature_validation_credential", "id", "Signature validation credential", "Not supported.", false),
		readOnlyField("last_update_failed", "boolean", "Last update failed", "", false),
		readOnlyField("last_updated", "datetime", "Last updated", "", false),
	)
}

func (s *Server) projects() *resource.Resource[proj] {
	list := func(detail bool) func(context.Context, *query.Query, int, int) ([]proj, error) {
		return func(ctx context.Context, q *query.Query, limit, offset int) ([]proj, error) {
			return s.listProjects(ctx, q, detail, limit, offset)
		}
	}
	return &resource.Resource[proj]{
		ListName: "Project List", DetailName: "Project Detail", Path: "projects",
		Schema:   project.Schema,
		Fields:   projectFields(),
		NamedURL: [][]string{{"name"}, {"organization__name"}},
		List:     list(true),
		ListPage: func(r *http.Request, q *query.Query, limit, offset int) ([]proj, error) {
			return list(false)(r.Context(), q, limit, offset)
		},
		Count: s.Projects.Count,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.Visible(ctx, currentUser(ctx), rbac.ViewProject)
		},
		ID:     func(p proj) int64 { return p.ID },
		Render: renderProject,
		Create: s.createProject,
		Update: s.updateProject,
		Delete: s.deleteProject,
		CanCreate: func(ctx context.Context) (bool, error) {
			return s.RBAC.HasAnywhere(ctx, currentUser(ctx), rbac.AddProject)
		},
		CanUpdate: func(ctx context.Context, p proj) (bool, error) {
			return s.RBAC.Has(ctx, currentUser(ctx), rbac.ChangeProject, &rbac.Object{Type: rbac.TypeProject, ID: p.ID})
		},
	}
}

// environmentRefs 以 id 查詢 execution environment 的摘要。
func (s *Server) environmentRefs(ctx context.Context, ids []int64) (map[int64]*environmentRef, error) {
	out := map[int64]*environmentRef{}
	if len(ids) == 0 {
		return out, nil
	}
	found, err := s.Environments.ByID(ctx, ids)
	for id, e := range found {
		out[id] = newEnvironmentRef(e)
	}
	return out, err
}

func newEnvironmentRef(e executionenv.ExecutionEnvironment) *environmentRef {
	return &environmentRef{ID: e.ID, Name: e.Name, Description: e.Description, Image: e.Image}
}

// listProjects 的 detail 為 true 時另外查詢實際使用的 execution environment。
func (s *Server) listProjects(ctx context.Context, q *query.Query, detail bool, limit, offset int) ([]proj, error) {
	items, err := s.Projects.List(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	var orgIDs, credIDs, envIDs, jobIDs []int64
	add := func(ids *[]int64, id *int64) {
		if id != nil {
			*ids = append(*ids, *id)
		}
	}
	for _, p := range items {
		orgIDs = append(orgIDs, p.OrganizationID)
		add(&credIDs, p.CredentialID)
		add(&envIDs, p.DefaultEnvironmentID)
		add(&jobIDs, p.CurrentUpdateID)
		add(&jobIDs, p.LastUpdateID)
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
	out := make([]proj, len(items))
	for i, p := range items {
		out[i] = proj{WithUpdates: p, Common: cs[i], current: find(p.CurrentUpdateID), last: find(p.LastUpdateID)}
		if o, ok := orgs[p.OrganizationID]; ok {
			out[i].org = &orgSummary{ID: o.ID, Name: o.Name, Description: o.Description}
		}
		if p.CredentialID != nil {
			out[i].cred = creds[*p.CredentialID]
		}
		if p.DefaultEnvironmentID != nil {
			out[i].env = envs[*p.DefaultEnvironmentID]
		}
		if !detail {
			continue
		}
		e, err := s.Environments.Resolve(ctx, executionenv.Sources{
			Environments: []*int64{p.DefaultEnvironmentID}, Organizations: []*int64{&p.OrganizationID},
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

func renderProject(c *resource.Context, p proj) any {
	var orgName []string
	if p.org != nil {
		orgName = []string{p.org.Name}
	}
	rel := related(c, "projects", resource.NamedURL([]string{p.Name}, orgName), p.CreatedByID, p.ModifiedByID)
	ref := func(name, path string, id *int64) {
		if id != nil {
			rel = append(rel, link{name, c.URL(path, *id)})
		}
	}
	ref("credential", "credentials", p.CredentialID)
	ref("current_job", "project_updates", p.CurrentUpdateID)
	ref("last_job", "project_updates", p.LastUpdateID)
	rel = append(rel, sub(c, "projects", p.ID, "playbooks", "update", "project_updates", "activity_stream")...)
	ref("organization", "organizations", &p.OrganizationID)
	ref("default_environment", eePath, p.DefaultEnvironmentID)
	ref("current_update", "project_updates", p.CurrentUpdateID)
	ref("last_update", "project_updates", p.LastUpdateID)

	out := projectJSON{
		ID: p.ID, Type: "project", URL: c.URL("projects", p.ID), Related: rel,
		SummaryFields: projectSummary{
			Organization: p.org, DefaultEnvironment: p.env, Credential: p.cred, LastUpdate: summarizeUpdate(p.last),
			CurrentUpdate: summarizeUpdate(p.current), CurrentJob: summarizeUpdate(p.current),
			CreatedBy: p.CreatedBy, ModifiedBy: p.ModifiedBy, ResolvedEnvironment: p.resolved,
		},
		Created: p.Created, Modified: p.Modified, Name: p.Name, Description: p.Description,
		projectOptions: newProjectOptions(p.Settings, p.SCMRevision), Status: p.status(), Organization: p.OrganizationID,
		SCMUpdateOnLaunch: p.SCMUpdateOnLaunch, SCMUpdateCacheTimeout: p.SCMUpdateCacheTimeout, AllowOverride: p.AllowOverride,
		DefaultEnvironment: p.DefaultEnvironmentID,
	}
	if l := p.last; l != nil {
		out.LastJobRun, out.LastUpdated, out.LastJobFailed, out.LastUpdateFailed = l.Finished, l.Finished, l.Failed, l.Failed
		out.SummaryFields.LastJob = &lastJobSummary{
			objectSummary: objectSummary{l.ID, l.Name, l.Description}, Finished: l.Finished, Status: l.Status, Failed: l.Failed, CanceledOn: l.CanceledOn,
		}
	}
	return out
}

// projectInput 取出請求中的欄位。cur 是目前的內容，建立時是 nil：送出目前的關聯物件不需要看得到它們。PUT 沒有送出的
// organization、credential 與 default_environment 保留原本的值（ADR 0052）。
func (s *Server) projectInput(ctx context.Context, p *resource.Payload, cur *project.Project) (project.Changes, error) {
	var ch project.Changes
	if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: maxResourceName, NullAsEmpty: true}); ok {
		ch.Name = &v
	}
	ch.Description = textInput(p, "description", 0)
	unsupportedText := func(name string) {
		if v, ok := p.String(name, resource.StringField{AllowBlank: true, NullAsEmpty: true}); ok && v != "" {
			p.AddError(name, "This field is not supported.")
		}
	}
	unsupportedText("local_path")
	ch.SCMType, ch.SCMURL = textInput(p, "scm_type", 0), textInput(p, "scm_url", project.MaxURL)
	ch.SCMBranch, ch.SCMRefspec = textInput(p, "scm_branch", project.MaxBranch), textInput(p, "scm_refspec", project.MaxRefspec)
	ch.SCMClean = boolInput(p, "scm_clean", false)
	if v, ok := p.Bool("scm_track_submodules", resource.BoolField{NullAsFalse: true}); ok && v {
		p.AddError("scm_track_submodules", "Tracking the latest commit of submodules is not supported.")
	}
	ch.SCMDeleteOnUpdate = boolInput(p, "scm_delete_on_update", false)
	ch.Timeout = secondsInput(p, "timeout")
	ch.SCMUpdateOnLaunch = boolInput(p, "scm_update_on_launch", false)
	ch.SCMUpdateCacheTimeout = secondsInput(p, "scm_update_cache_timeout")
	ch.AllowOverride = boolInput(p, "allow_override", false)
	unsupportedText("custom_virtualenv")
	if v, ok := rawValue(p, "signature_validation_credential"); ok && v != nil {
		p.AddError("signature_validation_credential", "This field is not supported.")
	}

	var was project.Project
	var curOrg *int64
	if cur != nil {
		was, curOrg = *cur, &cur.OrganizationID
	}
	ref := func(name, typ string, f resource.RefField, cur *int64) (*int64, bool, error) {
		return s.visibleRef(ctx, p, name, typ, f, cur)
	}
	org, _, err := ref("organization", rbac.TypeOrganization, resource.RefField{Required: cur == nil}, curOrg)
	if err != nil {
		return ch, err
	}
	ch.Organization = org
	if id, ok, err := ref("credential", rbac.TypeCredential, resource.RefField{AllowNull: true}, was.CredentialID); err != nil {
		return ch, err
	} else if ok {
		ch.Credential = &id
	}
	if id, ok, err := ref("default_environment", rbac.TypeExecutionEnvironment, resource.RefField{AllowNull: true}, was.DefaultEnvironmentID); err != nil {
		return ch, err
	} else if ok {
		ch.DefaultEnvironment = &id
	}
	return ch, p.Err()
}

// visibleRef 取出請求中的關聯物件 name，除了目前的 cur 以外都要看得到。ok 表示請求中有合格的值。
func (s *Server) visibleRef(ctx context.Context, p *resource.Payload, name, typ string, f resource.RefField, cur *int64) (id *int64, ok bool, err error) {
	id, ok = p.Ref(name, f)
	if !ok || id == nil || cur != nil && *cur == *id {
		return id, ok, nil
	}
	visible, err := s.RBAC.CanViewObject(ctx, currentUser(ctx), rbac.Object{Type: typ, ID: *id})
	if err == nil && !visible {
		p.RefNotFound(name, *id)
	}
	return id, true, err
}

// secondsInput 取出秒數，建立與 PUT 時沒有送出則是 0。
func secondsInput(p *resource.Payload, name string) *int32 {
	if v, ok := p.Int(name, resource.IntField{Min: new(int64(0)), Max: new(int64(math.MaxInt32))}); ok {
		return new(int32(v)) //nolint:gosec // G115：上面限制了範圍
	}
	if !p.Partial && !p.Has(name) {
		return new(int32(0))
	}
	return nil
}

func (s *Server) createProject(ctx context.Context, p *resource.Payload) (proj, error) {
	if err := s.checkRelated(ctx, p, "organization", "Organization", rbac.TypeOrganization, rbac.AddProject); err != nil {
		return proj{}, err
	}
	ch, err := s.projectInput(ctx, p, nil)
	if err != nil {
		return proj{}, err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return proj{}, err
	}
	next := ch.Apply(project.Project{})
	check := func(ctx context.Context, rb *rbac.Service, actor identity.User) error {
		if err := requireAs(ctx, rb, actor, rbac.AddProject, rbac.TypeOrganization, next.OrganizationID); err != nil {
			return err
		}
		return requireCredentialUse(ctx, rb, actor, nil, next.CredentialID)
	}
	if err := check(ctx, rb, currentUser(ctx)); err != nil {
		return proj{}, err
	}
	var created project.Project
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error { return s.Projects.Hold(ctx, tx, ch) },
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			err := check(ctx, rb, actor)
			if err == nil {
				created, err = s.Projects.Create(ctx, tx, &actor.ID, next)
			}
			return err
		})
	if err != nil {
		return proj{}, err
	}
	return reload(ctx, s.projects(), created.ID)
}

// updateProject 修改 project。需要 change_project；移到其他組織時另外需要新組織的 add_project，使用新的 credential 或把
// credential 用在其他網址或 execution environment 時需要 use_credential。
func (s *Server) updateProject(ctx context.Context, cur proj, p *resource.Payload) (proj, error) {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return proj{}, err
	}
	actor := currentUser(ctx)
	if err := requireAs(ctx, rb, actor, rbac.ChangeProject, rbac.TypeProject, cur.ID); err != nil {
		return proj{}, err
	}
	ch, err := s.projectInput(ctx, p, &cur.Project)
	if err != nil {
		return proj{}, err
	}
	check := func(ctx context.Context, rb *rbac.Service, actor identity.User, cur project.Project) error {
		if err := requireAs(ctx, rb, actor, rbac.ChangeProject, rbac.TypeProject, cur.ID); err != nil {
			return err
		}
		next := ch.Apply(cur)
		if next.OrganizationID != cur.OrganizationID {
			if err := requireAs(ctx, rb, actor, rbac.AddProject, rbac.TypeOrganization, next.OrganizationID); err != nil {
				return err
			}
		}
		used := cur.CredentialID
		if project.RedirectsCredential(cur, next) {
			used = nil
		}
		return requireCredentialUse(ctx, rb, actor, used, next.CredentialID)
	}
	if err := check(ctx, rb, actor, cur.Project); err != nil {
		return proj{}, err
	}
	var locked project.Project
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Projects.Lock(ctx, tx, cur.ID, ch)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			err := check(ctx, rb, actor, locked)
			if err == nil {
				_, err = s.Projects.Update(ctx, tx, &actor.ID, locked, ch, func(ctx context.Context, t project.MovedTemplate) error {
					return requireTemplateMove(ctx, rb, actor, t)
				})
			}
			return err
		})
	if err != nil {
		return proj{}, err
	}
	return reload(ctx, s.projects(), cur.ID)
}

// withProject 在交易中鎖住 project，確認 actor 有 perm 後執行 fn。
func (s *Server) withProject(ctx context.Context, id int64, perm string, fn func(ctx context.Context, tx pgx.Tx, actor *int64, p project.Project) error) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := requireAs(ctx, rb, currentUser(ctx), perm, rbac.TypeProject, id); err != nil {
		return err
	}
	var locked project.Project
	return s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Projects.Lock(ctx, tx, id, project.Changes{})
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := requireAs(ctx, rb, actor, perm, rbac.TypeProject, id); err != nil {
				return err
			}
			return fn(ctx, tx, &actor.ID, locked)
		})
}

func (s *Server) deleteProject(ctx context.Context, p proj) error {
	return s.withProject(ctx, p.ID, rbac.DeleteProject, s.Projects.Delete)
}

// launchUpdate 是 POST projects/<id>/update/。回應同 AWX：project_update 是新的 update 的 id，之後是它的內容。
func (s *Server) launchUpdate(updates *resource.Resource[projUpdate]) func(context.Context, *resource.Context, proj) (*resource.Accepted, error) {
	return func(ctx context.Context, c *resource.Context, p proj) (*resource.Accepted, error) {
		var id int64
		err := s.withProject(ctx, p.ID, rbac.UpdateProject, func(ctx context.Context, tx pgx.Tx, actor *int64, p project.Project) error {
			u, err := s.Projects.Launch(ctx, tx, actor, p)
			id = u.ID
			return err
		})
		if err != nil {
			return nil, err
		}
		u, err := reload(ctx, updates, id)
		if err != nil {
			return nil, err
		}
		return &resource.Accepted{Location: c.URL(updates.Path, id), Body: struct {
			ProjectUpdate int64 `json:"project_update"`
			projectUpdateJSON
		}{id, newProjectUpdateJSON(c, u, true)}}, nil
	}
}

// registerProjects 掛上 projects/、project_updates/ 與它們的子端點（ADR 0052）。
func (s *Server) registerProjects(mux *http.ServeMux, prefix string, orgs *resource.Resource[organization], activity *resource.Resource[activityapi.Entry]) {
	projects, updates := s.projects(), s.projectUpdates()
	resource.Register(mux, s.api, prefix, projects)
	resource.Register(mux, s.api, prefix, updates)
	registerJobOutput(s, mux, prefix, jobOutput[projUpdate]{
		Type: job.TypeProjectUpdate, Name: "Project Update", Parent: updates, Job: func(u projUpdate) job.Job { return u.Job },
	})
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[projUpdate]{
		Name: "Project Update Cancel", Parent: updates, Path: "cancel", Post: s.cancelUpdate,
		Get: func(_ *http.Request, u projUpdate) (any, error) {
			return map[string]bool{"can_cancel": !u.Status.Done()}, nil
		},
	})

	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[proj]{
		Name: "Project Playbooks", Parent: projects, Path: "playbooks",
		Get: func(r *http.Request, p proj) (any, error) { return s.Projects.Playbooks(r.Context(), p.ID) },
	})
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[proj]{
		Name: "Project Update View", Parent: projects, Path: "update", Post: s.launchUpdate(updates),
		Get: func(*http.Request, proj) (any, error) { return map[string]bool{"can_update": true}, nil },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[proj, projUpdate]{
		Name: "Project Updates List", Parent: projects, Child: updates, Path: "project_updates",
		Filter: func(p proj) query.Cond { return project.UpdateSchema.Eq("project", p.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[proj, activityapi.Entry]{
		Name: "Project Activity Stream List", Parent: projects, Child: activity, Path: "activity_stream",
		Filter: func(p proj) query.Cond { return audit.ObjectIs(audit.TypeProject, p.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[organization, proj]{
		Name: "Organization Projects List", Parent: orgs, Child: projects, Path: "projects",
		Filter: func(o organization) query.Cond { return project.Schema.Eq("organization", o.ID) },
	})
}
