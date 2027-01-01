package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// launchJSON 是 GET job_templates/<id>/launch/ 的內容，欄位與順序同 AWX 的 JobLaunchSerializer。
type launchJSON struct {
	CanStartWithoutUserInput bool     `json:"can_start_without_user_input"`
	PasswordsNeededToStart   []string `json:"passwords_needed_to_start"`
	askJSON
	SurveyEnabled           bool           `json:"survey_enabled"`
	VariablesNeededToStart  []string       `json:"variables_needed_to_start"`
	CredentialNeededToStart bool           `json:"credential_needed_to_start"`
	InventoryNeededToStart  bool           `json:"inventory_needed_to_start"`
	JobTemplateData         launchTemplate `json:"job_template_data"`
	Defaults                launchDefaults `json:"defaults"`
}

type launchTemplate struct {
	Name        string `json:"name"`
	ID          int64  `json:"id"`
	Description string `json:"description"`
}

type launchDefaults struct {
	ExtraVars            string             `json:"extra_vars"`
	DiffMode             bool               `json:"diff_mode"`
	Limit                string             `json:"limit"`
	JobTags              string             `json:"job_tags"`
	SkipTags             string             `json:"skip_tags"`
	JobType              string             `json:"job_type"`
	Verbosity            int32              `json:"verbosity"`
	Inventory            launchInventory    `json:"inventory"`
	Credentials          []launchCredential `json:"credentials,omitempty"` // 沒有時省略，同 AWX
	SCMBranch            string             `json:"scm_branch"`
	ExecutionEnvironment launchEnvironment  `json:"execution_environment"`
	Forks                int32              `json:"forks"`
	JobSliceCount        int                `json:"job_slice_count"`
	Timeout              int32              `json:"timeout"`
	InstanceGroups       []int64            `json:"instance_groups"`
}

type launchInventory struct {
	Name *string `json:"name"`
	ID   *int64  `json:"id"`
}

type launchEnvironment struct {
	ID   int64  `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type launchCredential struct {
	ID              int64    `json:"id"`
	Name            string   `json:"name"`
	CredentialType  int64    `json:"credential_type"`
	PasswordsNeeded []string `json:"passwords_needed"`
	VaultID         any      `json:"vault_id,omitempty"` // 只有 Vault
}

func (s *Server) launchInfo(r *http.Request, t jobTemplate) (any, error) {
	ctx := r.Context()
	ids := make([]int64, len(t.creds))
	for i, c := range t.creds {
		ids[i] = c.ID
	}
	needed, err := s.JobTemplates.PasswordsNeeded(ctx, ids)
	if err != nil {
		return nil, err
	}
	var creds []launchCredential
	if len(ids) > 0 {
		types, err := s.Credentials.ListTypes(ctx, query.New(credential.TypeSchema), -1, 0)
		if err != nil {
			return nil, err
		}
		q := query.New(credential.Schema)
		q.And(identityapi.IDIn(ids))
		items, err := s.Credentials.List(ctx, q, -1, 0)
		if err != nil {
			return nil, err
		}
		for _, c := range items {
			x := launchCredential{ID: c.ID, Name: c.Name, CredentialType: c.CredentialTypeID, PasswordsNeeded: nonNil(needed[c.ID])}
			i := slices.IndexFunc(types, func(t credential.Type) bool { return t.ID == c.CredentialTypeID })
			if i >= 0 && types[i].Kind == "vault" {
				inputs, err := c.Display(types[i])
				if err != nil {
					return nil, err
				}
				if x.VaultID = inputs["vault_id"]; x.VaultID == nil {
					x.VaultID = ""
				}
			}
			creds = append(creds, x)
		}
	}
	o := t.Options
	out := launchJSON{
		PasswordsNeededToStart: passwordNames(needed), askJSON: newAskJSON(t.Ask), VariablesNeededToStart: []string{},
		InventoryNeededToStart: t.InventoryID == nil, JobTemplateData: launchTemplate{t.Name, t.ID, t.Description},
		Defaults: launchDefaults{
			ExtraVars: o.ExtraVars, DiffMode: o.DiffMode, Limit: o.Limit, JobTags: o.JobTags, SkipTags: o.SkipTags, JobType: o.JobType,
			Verbosity: o.Verbosity, Credentials: creds, SCMBranch: o.SCMBranch, Forks: o.Forks, JobSliceCount: 1, Timeout: o.Timeout,
			InstanceGroups: []int64{},
		},
	}
	if t.inventory != nil {
		out.Defaults.Inventory = launchInventory{&t.inventory.Name, &t.inventory.ID}
	}
	if t.env != nil {
		out.Defaults.ExecutionEnvironment = launchEnvironment{t.env.ID, t.env.Name}
	}
	out.CanStartWithoutUserInput = t.Ask == jobtemplate.Ask{} && len(out.PasswordsNeededToStart) == 0 && !out.InventoryNeededToStart
	return out, nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// passwordNames 合併各 credential 需要的密碼的名稱。
func passwordNames(needed map[int64][]string) []string {
	out := []string{}
	for _, names := range needed {
		out = append(out, names...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// launchInput 取出啟動時提供的值。看不到的 inventory、credential 與 execution environment 視為不存在，job template 原有的
// 除外。
func (s *Server) launchInput(ctx context.Context, p *resource.Payload, t jobTemplate) (jobtemplate.Prompts, error) {
	var out jobtemplate.Prompts
	if raw, ok := p.Raw("inventory_id"); ok && !p.Has("inventory") { // 舊的名稱，同 AWX
		p.Set("inventory", raw)
	}
	if v, ok := rawValue(p, "extra_vars"); ok {
		var err error
		switch v := v.(type) {
		case nil:
			p.AddError("extra_vars", "This field may not be null.")
		case map[string]any:
			out.ExtraVars = v
		case string:
			out.ExtraVars, err = inventory.ParseVariables(v)
		default:
			raw, _ := p.Raw("extra_vars")
			_, err = inventory.ParseVariables(string(raw))
		}
		if err != nil {
			p.AddError("extra_vars", err.Error())
		}
	}
	for name, dst := range map[string]**string{
		"scm_branch": &out.SCMBranch, "limit": &out.Limit, "job_tags": &out.JobTags, "skip_tags": &out.SkipTags, "job_type": &out.JobType,
	} {
		if v, ok := p.String(name, resource.StringField{AllowBlank: name != "job_type"}); ok {
			*dst = &v
		}
	}
	if p.Has("verbosity") {
		out.Verbosity = int32Input(p, "verbosity", 0)
	}
	if p.Has("forks") {
		out.Forks = int32Input(p, "forks", 0)
	}
	if p.Has("timeout") {
		out.Timeout = int32Input(p, "timeout", -1<<31)
	}
	if v, ok := p.Bool("diff_mode", resource.BoolField{}); ok {
		out.DiffMode = &v
	}
	for _, f := range []struct {
		name, typ string
		cur       *int64
		dst       **int64
	}{
		{"inventory", rbac.TypeInventory, t.InventoryID, &out.InventoryID},
		{"execution_environment", rbac.TypeExecutionEnvironment, t.EnvironmentID, &out.EnvironmentID},
	} {
		id, ok, err := s.visibleRef(ctx, p, f.name, f.typ, resource.RefField{}, f.cur)
		if err != nil {
			return out, err
		}
		if ok {
			*f.dst = id
		}
	}
	if p.Has("credentials") {
		ids, ok := p.Refs("credentials")
		if ok {
			out.Credentials = nonNil(ids)
		}
		for _, id := range ids {
			if slices.ContainsFunc(t.creds, func(c jobCredential) bool { return c.ID == id }) {
				continue
			}
			visible, err := s.RBAC.CanViewObject(ctx, currentUser(ctx), rbac.Object{Type: rbac.TypeCredential, ID: id})
			if err != nil {
				return out, err
			}
			if !visible {
				p.RefNotFound("credentials", id)
			}
		}
	}
	return out, p.Err()
}

// launchPasswords 取出啟動時輸入的密碼；沒有 credential_passwords 時，密碼也可以直接放在請求中，同 AWX。內容是明文，
// 不可記錄。
func launchPasswords(p *resource.Payload) (map[string]string, error) {
	raw, ok := p.Raw("credential_passwords")
	if !ok {
		return topLevelStrings(p), nil
	}
	out := map[string]string{}
	var values map[string]any
	if json.Unmarshal(raw, &values) != nil { // 錯誤的內容可能含有密碼
		return nil, resource.FieldError("credential_passwords", "Expected a dictionary of strings.")
	}
	for name, v := range values {
		if s, ok := v.(string); ok {
			out[name] = s
		}
	}
	return out, nil
}

// topLevelStrings 回傳請求中值是字串的欄位，其中可能有密碼，不可記錄。
func topLevelStrings(p *resource.Payload) map[string]string {
	out := map[string]string{}
	for _, name := range p.Names() {
		if v, ok := rawValue(p, name); ok {
			if s, ok := v.(string); ok {
				out[name] = s
			}
		}
	}
	return out
}

// launched 是啟動與 relaunch 的回應：job 是新的 job 的 id，之後是它的內容。
type launched struct {
	Job     int64          `json:"job"`
	Ignored map[string]any `json:"ignored_fields,omitzero"`
	jobJSON
}

// launchJob 是 POST job_templates/<id>/launch/。
func (s *Server) launchJob(ctx context.Context, c *resource.Context, t jobTemplate, p *resource.Payload) (*resource.Accepted, error) {
	if err := s.require(ctx, rbac.ExecuteJobTemplate, rbac.TypeJobTemplate, t.ID); err != nil {
		return nil, err
	}
	passwords, err := launchPasswords(p)
	if err != nil {
		return nil, err
	}
	prompts, err := s.launchInput(ctx, p, t)
	if err != nil {
		return nil, err
	}
	l, id, err := s.startJob(ctx, passwords, func(ctx context.Context, tx pgx.Tx) (*jobtemplate.Launch, error) {
		return s.JobTemplates.PrepareLaunch(ctx, tx, t.ID, prompts)
	}, nil)
	if err != nil {
		return nil, err
	}
	ignored := map[string]any{}
	for _, name := range l.Ignored {
		ignored[name], _ = rawValue(p, name)
	}
	for _, name := range []string{"labels", "instance_groups", "job_slice_count"} { // 還沒有支援
		v, ok := rawValue(p, name)
		if list, isList := v.([]any); ok && v != nil && (!isList || len(list) > 0) {
			ignored[name] = v
		}
	}
	return s.launchedJob(ctx, c, id, ignored)
}

// startJob 在交易中以 prepare 準備 job、檢查權限後啟動，回傳新的 job 的 id。old 是 relaunch 的 job，啟動時是 nil。
func (s *Server) startJob(ctx context.Context, passwords map[string]string, prepare func(ctx context.Context, tx pgx.Tx) (*jobtemplate.Launch, error),
	old *jobtemplate.Job,
) (l *jobtemplate.Launch, id int64, err error) {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return nil, 0, err
	}
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			l, err = prepare(ctx, tx)
			return err
		},
		func(ctx context.Context, _ pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := requireLaunch(ctx, rb, actor, l, old); err != nil {
				return err
			}
			j, err := l.Run(ctx, &actor.ID, passwords)
			id = j.ID
			return err
		})
	if le, ok := errors.AsType[*inventory.HostLimitError](err); ok {
		err = &resource.PermissionError{Detail: le.Error()}
	}
	return l, id, err
}

// requireLaunch 檢查 actor 能不能啟動 l（ADR 0053）：job template 的執行權限，以及不在 job template 中的 inventory、credential 與
// execution environment 的權限。job template 已經刪除時，依 old 的組織，並需要使用內容的權限。
func requireLaunch(ctx context.Context, rb *rbac.Service, actor identity.User, l *jobtemplate.Launch, old *jobtemplate.Job) error {
	inv, env := l.Prompts.InventoryID, l.Prompts.EnvironmentID
	if l.Template != nil {
		perms := []string{rbac.ExecuteJobTemplate}
		if l.Unprompted {
			perms = append(perms, rbac.ChangeJobTemplate)
		}
		for _, perm := range perms {
			if err := requireAs(ctx, rb, actor, perm, rbac.TypeJobTemplate, l.Template.ID); err != nil {
				return err
			}
		}
	} else {
		if err := allowed(rb.HasOnParent(ctx, actor, rbac.ExecuteJobTemplate, old.OrganizationID)); err != nil {
			return err
		}
		if l.Options.ProjectID != nil {
			if err := requireAs(ctx, rb, actor, rbac.UseProject, rbac.TypeProject, *l.Options.ProjectID); err != nil {
				return err
			}
		}
		inv, env = l.Options.InventoryID, l.Options.EnvironmentID
	}
	if env != nil {
		if err := allowed(rb.CanViewObject(ctx, actor, rbac.Object{Type: rbac.TypeExecutionEnvironment, ID: *env})); err != nil {
			return err
		}
	}
	return requireTemplateUse(ctx, rb, actor, inv, l.AddedCredentials())
}

func (s *Server) launchedJob(ctx context.Context, c *resource.Context, id int64, ignored map[string]any) (*resource.Accepted, error) {
	j, err := reload(ctx, s.jobs(), id)
	if err != nil {
		return nil, err
	}
	return &resource.Accepted{Location: c.URL(jobsPath, id), Body: launched{id, ignored, newJobJSON(c, j, true)}}, nil
}
