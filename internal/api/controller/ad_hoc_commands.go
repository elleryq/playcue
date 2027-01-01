package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/activityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

const adHocPath = "ad_hoc_commands"

// adHocCommand 是列表中的 ad hoc command 與它的關聯物件。
type adHocCommand struct {
	adhoc.Command
	inventory *parentSummary
	cred      *credentialRef
	env       *environmentRef
	createdBy *userSummary
}

// envID 是實際使用的 execution environment，還沒決定時是指定的。
func (c adHocCommand) envID() *int64 {
	if c.ExecutionEnvironmentID != nil {
		return c.ExecutionEnvironmentID
	}
	return c.EnvironmentID
}

// adHocCommandJSON 是 AWX AdHocCommandSerializer 的欄位與順序，host_status_counts 只在詳細頁。name 是 module 的名稱。
type adHocCommandJSON struct {
	ID            int64          `json:"id"`
	Type          string         `json:"type"`
	URL           string         `json:"url"`
	Related       links          `json:"related"`
	SummaryFields adHocSummaries `json:"summary_fields"`
	Created       time.Time      `json:"created"`
	Modified      time.Time      `json:"modified"`
	Name          string         `json:"name"`
	unifiedJobJSON
	JobType          string           `json:"job_type"`
	Inventory        *int64           `json:"inventory"`
	Limit            string           `json:"limit"`
	Credential       *int64           `json:"credential"`
	ModuleName       string           `json:"module_name"`
	ModuleArgs       string           `json:"module_args"`
	Forks            int32            `json:"forks"`
	Verbosity        int32            `json:"verbosity"`
	ExtraVars        string           `json:"extra_vars"`
	BecomeEnabled    bool             `json:"become_enabled"`
	DiffMode         bool             `json:"diff_mode"`
	HostStatusCounts *json.RawMessage `json:"host_status_counts,omitempty"`
}

type adHocSummaries struct {
	Inventory            *parentSummary  `json:"inventory,omitempty"`
	ExecutionEnvironment *environmentRef `json:"execution_environment,omitempty"`
	Credential           *credentialRef  `json:"credential,omitempty"`
	CreatedBy            *userSummary    `json:"created_by,omitempty"`
}

func adHocFields() []render.Field {
	fields := slices.DeleteFunc(unifiedJobFields("ad hoc command", "Ad Hoc Command", [][2]any{{adhoc.LaunchManual, "Manual"}}), func(f render.Field) bool {
		return f.Name == "description" || f.Name == "unified_job_template" || f.Name == "execution_environment"
	})
	text := func(name, label, help, def string) render.Field {
		return field(name, render.FieldInfo{Type: "string", Label: label, HelpText: help, Filterable: new(true), HasDefault: true, Default: def})
	}
	ref := func(name, label, help string, required bool) render.Field {
		return field(name, render.FieldInfo{Type: "id", Label: label, HelpText: help, Filterable: new(true), Required: required, HasDefault: !required})
	}
	choice := func(name, label string, def any, choices [][2]any) render.Field {
		return field(name, render.FieldInfo{Type: "choice", Label: label, Filterable: new(true), HasDefault: true, Default: def, Choices: choices})
	}
	return append(fields,
		ref("execution_environment", "Execution environment", "The container image to be used for execution.", false),
		choice("job_type", "Job type", adhoc.TypeRun, jobTypeChoices),
		ref("inventory", "Inventory", "", true),
		text("limit", "Limit", "", ""),
		ref("credential", "Credential", "", false),
		text("module_name", "Module name", "One of the modules in the AD_HOC_COMMANDS setting.", adhoc.DefaultModule),
		text("module_args", "Module args", "", ""),
		intField("forks", "Forks", ""),
		choice("verbosity", "Verbosity", 0, verbosityChoices),
		text("extra_vars", "Extra vars", "", ""),
		flagField("become_enabled", "Become enabled", ""),
		flagField("diff_mode", "Diff mode", ""),
		readOnlyField("host_status_counts", "field", "Host status counts", "Playbook stats from the Ansible playbook_on_stats event.", false),
	)
}

func (s *Server) adHocCommands() *resource.Resource[adHocCommand] {
	return &resource.Resource[adHocCommand]{
		ListName: "Ad Hoc Command List", DetailName: "Ad Hoc Command Detail", Path: adHocPath,
		Schema: adhoc.Schema,
		Fields: adHocFields(),
		List:   s.listAdHocCommands,
		Count:  s.AdHocCommands.Count,
		// 看得到 inventory 就看得到，inventory 刪除之後由組織層級的權限決定。
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.VisibleThroughOrParent(ctx, currentUser(ctx), rbac.ViewInventory, "inventory_id",
				func(t string) string { return t + "j.organization_id" })
		},
		ID:     func(c adHocCommand) int64 { return c.ID },
		Render: func(c *resource.Context, a adHocCommand) any { return newAdHocJSON(c, a, c.Detail) },
		Create: s.createAdHocCommand,
		CanCreate: func(ctx context.Context) (bool, error) {
			return s.RBAC.HasAnywhere(ctx, currentUser(ctx), rbac.AdhocInventory)
		},
		Delete: func(ctx context.Context, c adHocCommand) error {
			return s.withAdHocCommand(ctx, c.Command, func(ctx context.Context, rb *rbac.Service, actor identity.User, c adhoc.Command) error {
				return requireAdHoc(ctx, rb, actor, rbac.DeleteInventory, c)
			}, s.AdHocCommands.Delete)
		},
	}
}

func (s *Server) listAdHocCommands(ctx context.Context, q *query.Query, limit, offset int) ([]adHocCommand, error) {
	items, err := s.AdHocCommands.List(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) { return items[i].CreatedByID, nil })
	if err != nil {
		return nil, err
	}
	out := make([]adHocCommand, len(items))
	refIDs := make([]jobRefIDs, len(items))
	var credIDs []int64
	for i, c := range items {
		out[i] = adHocCommand{Command: c, createdBy: cs[i].CreatedBy}
		refIDs[i] = jobRefIDs{inventory: c.InventoryID, env: out[i].envID()}
		if c.CredentialID != nil {
			credIDs = append(credIDs, *c.CredentialID)
		}
	}
	refs, err := s.jobRefs(ctx, refIDs)
	if err != nil {
		return nil, err
	}
	creds, err := s.credentialRefs(ctx, credIDs)
	if err != nil {
		return nil, err
	}
	for i, c := range items {
		out[i].inventory, out[i].env = refs[i].inventory, refs[i].env
		if c.CredentialID != nil {
			out[i].cred = creds[*c.CredentialID]
		}
	}
	return out, nil
}

// newAdHocJSON 的 full 為 false 時省略列表沒有的欄位。
func newAdHocJSON(c *resource.Context, a adHocCommand, full bool) adHocCommandJSON {
	var rel links
	ref := func(name, path string, id *int64) {
		if id != nil {
			rel = append(rel, link{name, c.URL(path, *id)})
		}
	}
	env := a.envID()
	ref("created_by", "users", a.CreatedByID)
	rel = append(rel, sub(c, adHocPath, a.ID, "stdout")...)
	ref("execution_environment", eePath, env)
	ref("inventory", "inventories", a.InventoryID)
	ref("credential", "credentials", a.CredentialID)
	rel = append(rel, sub(c, adHocPath, a.ID, "events", "activity_stream", "cancel", "relaunch")...)
	out := adHocCommandJSON{
		ID: a.ID, Type: string(job.TypeAdHocCommand), URL: c.URL(adHocPath, a.ID), Related: rel,
		SummaryFields: adHocSummaries{Inventory: a.inventory, ExecutionEnvironment: a.env, Credential: a.cred, CreatedBy: a.createdBy},
		Created:       a.Created, Modified: a.Modified, Name: a.ModuleName,
		unifiedJobJSON: newUnifiedJobJSON(c, a.Job, a.createdBy, env, full),
		JobType:        a.JobType, Inventory: a.InventoryID, Limit: a.Limit, Credential: a.CredentialID, ModuleName: a.ModuleName,
		ModuleArgs: a.ModuleArgs, Forks: a.Forks, Verbosity: a.Verbosity, ExtraVars: a.ExtraVars, BecomeEnabled: a.BecomeEnabled, DiffMode: a.DiffMode,
	}
	if full {
		out.HostStatusCounts = &a.HostStatusCounts
	}
	return out
}

// adHocInput 取出請求中的欄位，看不到的關聯物件視為不存在。
func (s *Server) adHocInput(ctx context.Context, p *resource.Payload) (adhoc.Options, error) {
	o := adhoc.Options{JobType: adhoc.TypeRun, ModuleName: adhoc.DefaultModule}
	if v, ok := p.String("job_type", resource.StringField{}); ok {
		o.JobType = v
	}
	if v, ok := p.String("module_name", resource.StringField{}); ok {
		o.ModuleName = v
	}
	for name, dst := range map[string]*string{"limit": &o.Limit, "module_args": &o.ModuleArgs, "extra_vars": &o.ExtraVars} {
		if v := textInput(p, name, 0); v != nil {
			*dst = *v
		}
	}
	for name, dst := range map[string]*int32{"forks": &o.Forks, "verbosity": &o.Verbosity} {
		if v := int32Input(p, name, 0); v != nil {
			*dst = *v
		}
	}
	for name, dst := range map[string]*bool{"become_enabled": &o.BecomeEnabled, "diff_mode": &o.DiffMode} {
		if v := boolInput(p, name, false); v != nil {
			*dst = *v
		}
	}
	for _, f := range []struct {
		name, typ string
		field     resource.RefField
		dst       **int64
	}{
		{"inventory", rbac.TypeInventory, resource.RefField{Required: true}, &o.InventoryID},
		{"credential", rbac.TypeCredential, resource.RefField{AllowNull: true}, &o.CredentialID},
		{"execution_environment", rbac.TypeExecutionEnvironment, resource.RefField{AllowNull: true}, &o.EnvironmentID},
	} {
		id, ok, err := s.visibleRef(ctx, p, f.name, f.typ, f.field, nil)
		if err != nil {
			return o, err
		}
		if ok {
			*f.dst = id
		}
	}
	return o, p.Err()
}

func (s *Server) createAdHocCommand(ctx context.Context, p *resource.Payload) (adHocCommand, error) {
	if err := s.checkRelated(ctx, p, "inventory", "Inventory", rbac.TypeInventory, rbac.AdhocInventory); err != nil {
		return adHocCommand{}, err
	}
	if p.Has("credential") {
		if err := s.checkRelated(ctx, p, "credential", "Credential", rbac.TypeCredential, rbac.UseCredential); err != nil {
			return adHocCommand{}, err
		}
	}
	o, err := s.adHocInput(ctx, p)
	if err != nil {
		return adHocCommand{}, err
	}
	return s.runAdHoc(ctx, p, o)
}

// runAdHoc 檢查權限與 o 之後啟動，密碼在 p 的最上層。
func (s *Server) runAdHoc(ctx context.Context, p *resource.Payload, o adhoc.Options) (adHocCommand, error) {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return adHocCommand{}, err
	}
	if err := requireAdHocRun(ctx, rb, currentUser(ctx), o); err != nil {
		return adHocCommand{}, err
	}
	if err := s.AdHocCommands.Check(ctx, o); err != nil {
		return adHocCommand{}, err
	}
	passwords := topLevelStrings(p)
	var created adhoc.Command
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error { return s.AdHocCommands.Hold(ctx, tx, o) },
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := requireAdHocRun(ctx, rb, actor, o); err != nil {
				return err
			}
			var err error
			created, err = s.AdHocCommands.Run(ctx, tx, &actor.ID, o, passwords)
			return err
		})
	if le, ok := errors.AsType[*inventory.HostLimitError](err); ok {
		err = &resource.PermissionError{Detail: le.Error()}
	}
	if err != nil {
		return adHocCommand{}, err
	}
	return reload(ctx, s.adHocCommands(), created.ID)
}

// requireAdHocRun 檢查 actor 能不能執行 o：inventory 的 adhoc 與 credential 的 use 權限，以及看得到 execution environment。
func requireAdHocRun(ctx context.Context, rb *rbac.Service, actor identity.User, o adhoc.Options) error {
	if o.InventoryID != nil {
		if err := requireAs(ctx, rb, actor, rbac.AdhocInventory, rbac.TypeInventory, *o.InventoryID); err != nil {
			return err
		}
	}
	if o.CredentialID != nil {
		if err := requireAs(ctx, rb, actor, rbac.UseCredential, rbac.TypeCredential, *o.CredentialID); err != nil {
			return err
		}
	}
	if o.EnvironmentID != nil {
		return allowed(rb.CanViewObject(ctx, actor, rbac.Object{Type: rbac.TypeExecutionEnvironment, ID: *o.EnvironmentID}))
	}
	return nil
}

// requireAdHoc 檢查 actor 對 c 有 inventory 的 perm；inventory 已經刪除時看組織層級的。
func requireAdHoc(ctx context.Context, rb *rbac.Service, actor identity.User, perm string, c adhoc.Command) error {
	if c.InventoryID != nil {
		return requireAs(ctx, rb, actor, perm, rbac.TypeInventory, *c.InventoryID)
	}
	return allowed(rb.HasOnParent(ctx, actor, perm, c.OrganizationID))
}

// withAdHocCommand 在交易中鎖住 c，以 check 確認 actor 的權限後執行 fn。
func (s *Server) withAdHocCommand(ctx context.Context, c adhoc.Command,
	check func(ctx context.Context, rb *rbac.Service, actor identity.User, c adhoc.Command) error,
	fn func(ctx context.Context, tx pgx.Tx, actor *int64, c adhoc.Command) error,
) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := check(ctx, rb, currentUser(ctx), c); err != nil {
		return err
	}
	var locked adhoc.Command
	return s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.AdHocCommands.Lock(ctx, tx, c.ID)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := check(ctx, rb, actor, locked); err != nil {
				return err
			}
			return fn(ctx, tx, &actor.ID, locked)
		})
}

// cancelAdHocCommand 是 POST ad_hoc_commands/<id>/cancel/：啟動它的人或能修改 inventory 的人可以取消，已經結束時回 405。
func (s *Server) cancelAdHocCommand(ctx context.Context, _ *resource.Context, c adHocCommand) (*resource.Accepted, error) {
	err := s.withAdHocCommand(ctx, c.Command, func(ctx context.Context, rb *rbac.Service, actor identity.User, c adhoc.Command) error {
		if c.CreatedByID != nil && *c.CreatedByID == actor.ID {
			return nil
		}
		return requireAdHoc(ctx, rb, actor, rbac.ChangeInventory, c)
	}, s.AdHocCommands.Cancel)
	if errors.Is(err, job.ErrState) {
		err = resource.ErrMethodNotAllowed
	}
	return &resource.Accepted{}, err
}

// relaunchedAdHoc 是 relaunch 的回應，ad_hoc_command 是新的 id。
type relaunchedAdHoc struct {
	AdHocCommand int64 `json:"ad_hoc_command"`
	adHocCommandJSON
}

// relaunchAdHocCommand 是 POST ad_hoc_commands/<id>/relaunch/。
func (s *Server) relaunchAdHocCommand(ctx context.Context, c *resource.Context, a adHocCommand, p *resource.Payload) (*resource.Accepted, error) {
	if err := requireAdHoc(ctx, s.RBAC, currentUser(ctx), rbac.AdhocInventory, a.Command); err != nil {
		return nil, err
	}
	o, err := adhoc.Relaunch(a.Command)
	if err != nil {
		return nil, err
	}
	next, err := s.runAdHoc(ctx, p, o)
	if err != nil {
		return nil, err
	}
	return &resource.Accepted{Location: c.URL(adHocPath, next.ID), Body: relaunchedAdHoc{next.ID, newAdHocJSON(c, next, true)}}, nil
}

func (s *Server) registerAdHocCommands(mux *http.ServeMux, prefix string, invs *resource.Resource[inv], activity *resource.Resource[activityapi.Entry]) {
	commands := s.adHocCommands()
	resource.Register(mux, s.api, prefix, commands)
	registerJobOutput(s, mux, prefix, jobOutput[adHocCommand]{
		Type: job.TypeAdHocCommand, Name: "Ad Hoc Command", Parent: commands, Job: func(c adHocCommand) job.Job { return c.Job },
	})
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[adHocCommand]{
		Name: "Ad Hoc Command Cancel", Parent: commands, Path: "cancel", Post: s.cancelAdHocCommand,
		Get: func(_ *http.Request, c adHocCommand) (any, error) {
			return map[string]bool{"can_cancel": !c.Status.Done()}, nil
		},
	})
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[adHocCommand]{
		Name: "Ad Hoc Command Relaunch", Parent: commands, Path: "relaunch", Launch: s.relaunchAdHocCommand,
		Get: func(r *http.Request, c adHocCommand) (any, error) {
			names := []string{}
			if c.CredentialID != nil {
				needed, err := s.JobTemplates.PasswordsNeeded(r.Context(), []int64{*c.CredentialID})
				if err != nil {
					return nil, err
				}
				names = passwordNames(needed)
			}
			return map[string][]string{"passwords_needed_to_start": names}, nil
		},
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[adHocCommand, activityapi.Entry]{
		Name: "Ad Hoc Command Activity Stream List", Parent: commands, Child: activity, Path: "activity_stream",
		Filter: func(c adHocCommand) query.Cond { return audit.ObjectIs(audit.TypeAdHocCommand, c.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[inv, adHocCommand]{
		Name: "Inventory Ad Hoc Commands List", Parent: invs, Child: commands, Path: adHocPath,
		Filter: func(i inv) query.Cond { return adhoc.Schema.Eq("inventory", i.ID) },
		Create: func(ctx context.Context, i inv, p *resource.Payload) (adHocCommand, error) {
			p.Set("inventory", i.ID)
			return s.createAdHocCommand(ctx, p)
		},
		CanCreate: func(ctx context.Context, i inv) (bool, error) {
			return s.RBAC.Has(ctx, currentUser(ctx), rbac.AdhocInventory, &rbac.Object{Type: rbac.TypeInventory, ID: i.ID})
		},
	})
}
