package jobtemplate

import (
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/db"
)

// Options 是 job template 與 job 共同的設定。
type Options struct {
	JobType           string `db:"job_type"`
	InventoryID       *int64 `db:"inventory_id"`
	ProjectID         *int64 `db:"project_id"`
	Playbook          string `db:"playbook"`
	SCMBranch         string `db:"scm_branch"`
	EnvironmentID     *int64 `db:"execution_environment_id"`
	Forks             int32  `db:"forks"`
	Limit             string `db:"host_limit"`
	Verbosity         int32  `db:"verbosity"`
	ExtraVars         string `db:"extra_vars"`
	JobTags           string `db:"job_tags"`
	SkipTags          string `db:"skip_tags"`
	StartAtTask       string `db:"start_at_task"`
	ForceHandlers     bool   `db:"force_handlers"`
	BecomeEnabled     bool   `db:"become_enabled"`
	DiffMode          bool   `db:"diff_mode"`
	AllowSimultaneous bool   `db:"allow_simultaneous"`
	Timeout           int32  `db:"timeout"`
}

// Ask 是啟動時可以提供哪些欄位。
type Ask struct {
	SCMBranch            bool `db:"ask_scm_branch_on_launch"`
	DiffMode             bool `db:"ask_diff_mode_on_launch"`
	Variables            bool `db:"ask_variables_on_launch"`
	Limit                bool `db:"ask_limit_on_launch"`
	Tags                 bool `db:"ask_tags_on_launch"`
	SkipTags             bool `db:"ask_skip_tags_on_launch"`
	JobType              bool `db:"ask_job_type_on_launch"`
	Verbosity            bool `db:"ask_verbosity_on_launch"`
	Inventory            bool `db:"ask_inventory_on_launch"`
	Credential           bool `db:"ask_credential_on_launch"`
	ExecutionEnvironment bool `db:"ask_execution_environment_on_launch"`
	Forks                bool `db:"ask_forks_on_launch"`
	Timeout              bool `db:"ask_timeout_on_launch"`
}

const optionColumns = "{t}.job_type, {t}.inventory_id, {t}.project_id, {t}.playbook, {t}.scm_branch, {t}.execution_environment_id, {t}.forks, {t}.host_limit, {t}.verbosity, {t}.extra_vars, {t}.job_tags, {t}.skip_tags, {t}.start_at_task, {t}.force_handlers, {t}.become_enabled, {t}.diff_mode, {t}.allow_simultaneous, {t}.timeout"

const askColumns = "{t}.ask_scm_branch_on_launch, {t}.ask_diff_mode_on_launch, {t}.ask_variables_on_launch, {t}.ask_limit_on_launch, {t}.ask_tags_on_launch, {t}.ask_skip_tags_on_launch, {t}.ask_job_type_on_launch, {t}.ask_verbosity_on_launch, {t}.ask_inventory_on_launch, {t}.ask_credential_on_launch, {t}.ask_execution_environment_on_launch, {t}.ask_forks_on_launch, {t}.ask_timeout_on_launch"

// OptionChanges 是要修改的設定，nil 表示不修改；指向 nil 的關聯會清除。
type OptionChanges struct {
	JobType           *string
	InventoryID       **int64
	ProjectID         **int64
	Playbook          *string
	SCMBranch         *string
	EnvironmentID     **int64
	Forks             *int32
	Limit             *string
	Verbosity         *int32
	ExtraVars         *string
	JobTags           *string
	SkipTags          *string
	StartAtTask       *string
	ForceHandlers     *bool
	BecomeEnabled     *bool
	DiffMode          *bool
	AllowSimultaneous *bool
	Timeout           *int32
}

func (ch OptionChanges) apply(o *Options) {
	set(&o.JobType, ch.JobType)
	set(&o.InventoryID, ch.InventoryID)
	set(&o.ProjectID, ch.ProjectID)
	set(&o.Playbook, ch.Playbook)
	set(&o.SCMBranch, ch.SCMBranch)
	set(&o.EnvironmentID, ch.EnvironmentID)
	set(&o.Forks, ch.Forks)
	set(&o.Limit, ch.Limit)
	set(&o.Verbosity, ch.Verbosity)
	set(&o.ExtraVars, ch.ExtraVars)
	set(&o.JobTags, ch.JobTags)
	set(&o.SkipTags, ch.SkipTags)
	set(&o.StartAtTask, ch.StartAtTask)
	set(&o.ForceHandlers, ch.ForceHandlers)
	set(&o.BecomeEnabled, ch.BecomeEnabled)
	set(&o.DiffMode, ch.DiffMode)
	set(&o.AllowSimultaneous, ch.AllowSimultaneous)
	set(&o.Timeout, ch.Timeout)
}

// AskChanges 是要修改的 Ask，nil 表示不修改。
type AskChanges struct {
	SCMBranch            *bool
	DiffMode             *bool
	Variables            *bool
	Limit                *bool
	Tags                 *bool
	SkipTags             *bool
	JobType              *bool
	Verbosity            *bool
	Inventory            *bool
	Credential           *bool
	ExecutionEnvironment *bool
	Forks                *bool
	Timeout              *bool
}

func (ch AskChanges) apply(a *Ask) {
	set(&a.SCMBranch, ch.SCMBranch)
	set(&a.DiffMode, ch.DiffMode)
	set(&a.Variables, ch.Variables)
	set(&a.Limit, ch.Limit)
	set(&a.Tags, ch.Tags)
	set(&a.SkipTags, ch.SkipTags)
	set(&a.JobType, ch.JobType)
	set(&a.Verbosity, ch.Verbosity)
	set(&a.Inventory, ch.Inventory)
	set(&a.Credential, ch.Credential)
	set(&a.ExecutionEnvironment, ch.ExecutionEnvironment)
	set(&a.Forks, ch.Forks)
	set(&a.Timeout, ch.Timeout)
}

func set[T any](dst, v *T) {
	if v != nil {
		*dst = *v
	}
}

func optionAudit() []audit.Field[Template] {
	return []audit.Field[Template]{
		{Name: "job_type", Get: func(t Template) any { return t.Options.JobType }},
		{Name: "inventory", Get: func(t Template) any { return t.Options.InventoryID }},
		{Name: "project", Get: func(t Template) any { return t.Options.ProjectID }},
		{Name: "playbook", Get: func(t Template) any { return t.Options.Playbook }},
		{Name: "scm_branch", Get: func(t Template) any { return t.Options.SCMBranch }},
		{Name: "execution_environment", Get: func(t Template) any { return t.Options.EnvironmentID }},
		{Name: "forks", Get: func(t Template) any { return t.Options.Forks }},
		{Name: "limit", Get: func(t Template) any { return t.Options.Limit }},
		{Name: "verbosity", Get: func(t Template) any { return t.Options.Verbosity }},
		{Name: "extra_vars", Get: func(t Template) any { return t.Options.ExtraVars }},
		{Name: "job_tags", Get: func(t Template) any { return t.Options.JobTags }},
		{Name: "skip_tags", Get: func(t Template) any { return t.Options.SkipTags }},
		{Name: "start_at_task", Get: func(t Template) any { return t.Options.StartAtTask }},
		{Name: "force_handlers", Get: func(t Template) any { return t.Options.ForceHandlers }},
		{Name: "become_enabled", Get: func(t Template) any { return t.Options.BecomeEnabled }},
		{Name: "diff_mode", Get: func(t Template) any { return t.Options.DiffMode }},
		{Name: "allow_simultaneous", Get: func(t Template) any { return t.Options.AllowSimultaneous }},
		{Name: "timeout", Get: func(t Template) any { return t.Options.Timeout }},
		{Name: "ask_scm_branch_on_launch", Get: func(t Template) any { return t.Ask.SCMBranch }},
		{Name: "ask_diff_mode_on_launch", Get: func(t Template) any { return t.Ask.DiffMode }},
		{Name: "ask_variables_on_launch", Get: func(t Template) any { return t.Ask.Variables }},
		{Name: "ask_limit_on_launch", Get: func(t Template) any { return t.Ask.Limit }},
		{Name: "ask_tags_on_launch", Get: func(t Template) any { return t.Ask.Tags }},
		{Name: "ask_skip_tags_on_launch", Get: func(t Template) any { return t.Ask.SkipTags }},
		{Name: "ask_job_type_on_launch", Get: func(t Template) any { return t.Ask.JobType }},
		{Name: "ask_verbosity_on_launch", Get: func(t Template) any { return t.Ask.Verbosity }},
		{Name: "ask_inventory_on_launch", Get: func(t Template) any { return t.Ask.Inventory }},
		{Name: "ask_credential_on_launch", Get: func(t Template) any { return t.Ask.Credential }},
		{Name: "ask_execution_environment_on_launch", Get: func(t Template) any { return t.Ask.ExecutionEnvironment }},
		{Name: "ask_forks_on_launch", Get: func(t Template) any { return t.Ask.Forks }},
		{Name: "ask_timeout_on_launch", Get: func(t Template) any { return t.Ask.Timeout }},
	}
}

// optionFields 是可以篩選的設定，關聯另外宣告。
func optionFields() []query.Field {
	return []query.Field{
		{Name: "job_type", Column: "{t}.job_type", Type: query.String},
		{Name: "playbook", Column: "{t}.playbook", Type: query.String},
		{Name: "scm_branch", Column: "{t}.scm_branch", Type: query.String},
		{Name: "forks", Column: "{t}.forks", Type: query.Int},
		{Name: "limit", Column: "{t}.host_limit", Type: query.String},
		{Name: "verbosity", Column: "{t}.verbosity", Type: query.Int},
		{Name: "extra_vars", Column: "{t}.extra_vars", Type: query.String},
		{Name: "job_tags", Column: "{t}.job_tags", Type: query.String},
		{Name: "skip_tags", Column: "{t}.skip_tags", Type: query.String},
		{Name: "start_at_task", Column: "{t}.start_at_task", Type: query.String},
		{Name: "force_handlers", Column: "{t}.force_handlers", Type: query.Bool},
		{Name: "become_enabled", Column: "{t}.become_enabled", Type: query.Bool},
		{Name: "diff_mode", Column: "{t}.diff_mode", Type: query.Bool},
		{Name: "allow_simultaneous", Column: "{t}.allow_simultaneous", Type: query.Bool},
		{Name: "timeout", Column: "{t}.timeout", Type: query.Int},
	}
}

func askFields() []query.Field {
	return []query.Field{
		{Name: "ask_scm_branch_on_launch", Column: "{t}.ask_scm_branch_on_launch", Type: query.Bool},
		{Name: "ask_diff_mode_on_launch", Column: "{t}.ask_diff_mode_on_launch", Type: query.Bool},
		{Name: "ask_variables_on_launch", Column: "{t}.ask_variables_on_launch", Type: query.Bool},
		{Name: "ask_limit_on_launch", Column: "{t}.ask_limit_on_launch", Type: query.Bool},
		{Name: "ask_tags_on_launch", Column: "{t}.ask_tags_on_launch", Type: query.Bool},
		{Name: "ask_skip_tags_on_launch", Column: "{t}.ask_skip_tags_on_launch", Type: query.Bool},
		{Name: "ask_job_type_on_launch", Column: "{t}.ask_job_type_on_launch", Type: query.Bool},
		{Name: "ask_verbosity_on_launch", Column: "{t}.ask_verbosity_on_launch", Type: query.Bool},
		{Name: "ask_inventory_on_launch", Column: "{t}.ask_inventory_on_launch", Type: query.Bool},
		{Name: "ask_credential_on_launch", Column: "{t}.ask_credential_on_launch", Type: query.Bool},
		{Name: "ask_execution_environment_on_launch", Column: "{t}.ask_execution_environment_on_launch", Type: query.Bool},
		{Name: "ask_forks_on_launch", Column: "{t}.ask_forks_on_launch", Type: query.Bool},
		{Name: "ask_timeout_on_launch", Column: "{t}.ask_timeout_on_launch", Type: query.Bool},
	}
}

func createParams(t Template, actor *int64) db.CreateJobTemplateParams {
	return db.CreateJobTemplateParams{
		Name:                            t.Name,
		Description:                     t.Description,
		OrganizationID:                  t.OrganizationID,
		JobType:                         t.Options.JobType,
		InventoryID:                     t.Options.InventoryID,
		ProjectID:                       t.Options.ProjectID,
		Playbook:                        t.Options.Playbook,
		ScmBranch:                       t.Options.SCMBranch,
		ExecutionEnvironmentID:          t.Options.EnvironmentID,
		Forks:                           t.Options.Forks,
		HostLimit:                       t.Options.Limit,
		Verbosity:                       t.Options.Verbosity,
		ExtraVars:                       t.Options.ExtraVars,
		JobTags:                         t.Options.JobTags,
		SkipTags:                        t.Options.SkipTags,
		StartAtTask:                     t.Options.StartAtTask,
		ForceHandlers:                   t.Options.ForceHandlers,
		BecomeEnabled:                   t.Options.BecomeEnabled,
		DiffMode:                        t.Options.DiffMode,
		AllowSimultaneous:               t.Options.AllowSimultaneous,
		Timeout:                         t.Options.Timeout,
		AskScmBranchOnLaunch:            t.Ask.SCMBranch,
		AskDiffModeOnLaunch:             t.Ask.DiffMode,
		AskVariablesOnLaunch:            t.Ask.Variables,
		AskLimitOnLaunch:                t.Ask.Limit,
		AskTagsOnLaunch:                 t.Ask.Tags,
		AskSkipTagsOnLaunch:             t.Ask.SkipTags,
		AskJobTypeOnLaunch:              t.Ask.JobType,
		AskVerbosityOnLaunch:            t.Ask.Verbosity,
		AskInventoryOnLaunch:            t.Ask.Inventory,
		AskCredentialOnLaunch:           t.Ask.Credential,
		AskExecutionEnvironmentOnLaunch: t.Ask.ExecutionEnvironment,
		AskForksOnLaunch:                t.Ask.Forks,
		AskTimeoutOnLaunch:              t.Ask.Timeout,
		ActorID:                         actor,
	}
}

func updateParams(t Template, actor *int64) db.UpdateJobTemplateParams {
	return db.UpdateJobTemplateParams{
		ID:                              t.ID,
		Name:                            t.Name,
		Description:                     t.Description,
		OrganizationID:                  t.OrganizationID,
		JobType:                         t.Options.JobType,
		InventoryID:                     t.Options.InventoryID,
		ProjectID:                       t.Options.ProjectID,
		Playbook:                        t.Options.Playbook,
		ScmBranch:                       t.Options.SCMBranch,
		ExecutionEnvironmentID:          t.Options.EnvironmentID,
		Forks:                           t.Options.Forks,
		HostLimit:                       t.Options.Limit,
		Verbosity:                       t.Options.Verbosity,
		ExtraVars:                       t.Options.ExtraVars,
		JobTags:                         t.Options.JobTags,
		SkipTags:                        t.Options.SkipTags,
		StartAtTask:                     t.Options.StartAtTask,
		ForceHandlers:                   t.Options.ForceHandlers,
		BecomeEnabled:                   t.Options.BecomeEnabled,
		DiffMode:                        t.Options.DiffMode,
		AllowSimultaneous:               t.Options.AllowSimultaneous,
		Timeout:                         t.Options.Timeout,
		AskScmBranchOnLaunch:            t.Ask.SCMBranch,
		AskDiffModeOnLaunch:             t.Ask.DiffMode,
		AskVariablesOnLaunch:            t.Ask.Variables,
		AskLimitOnLaunch:                t.Ask.Limit,
		AskTagsOnLaunch:                 t.Ask.Tags,
		AskSkipTagsOnLaunch:             t.Ask.SkipTags,
		AskJobTypeOnLaunch:              t.Ask.JobType,
		AskVerbosityOnLaunch:            t.Ask.Verbosity,
		AskInventoryOnLaunch:            t.Ask.Inventory,
		AskCredentialOnLaunch:           t.Ask.Credential,
		AskExecutionEnvironmentOnLaunch: t.Ask.ExecutionEnvironment,
		AskForksOnLaunch:                t.Ask.Forks,
		AskTimeoutOnLaunch:              t.Ask.Timeout,
		ActorID:                         actor,
	}
}

func convert(r db.JobTemplate) Template {
	return Template{
		ID:             r.ID,
		Name:           r.Name,
		Description:    r.Description,
		OrganizationID: r.OrganizationID,
		Options: Options{
			JobType:           r.JobType,
			InventoryID:       r.InventoryID,
			ProjectID:         r.ProjectID,
			Playbook:          r.Playbook,
			SCMBranch:         r.ScmBranch,
			EnvironmentID:     r.ExecutionEnvironmentID,
			Forks:             r.Forks,
			Limit:             r.HostLimit,
			Verbosity:         r.Verbosity,
			ExtraVars:         r.ExtraVars,
			JobTags:           r.JobTags,
			SkipTags:          r.SkipTags,
			StartAtTask:       r.StartAtTask,
			ForceHandlers:     r.ForceHandlers,
			BecomeEnabled:     r.BecomeEnabled,
			DiffMode:          r.DiffMode,
			AllowSimultaneous: r.AllowSimultaneous,
			Timeout:           r.Timeout,
		},
		Ask: Ask{
			SCMBranch:            r.AskScmBranchOnLaunch,
			DiffMode:             r.AskDiffModeOnLaunch,
			Variables:            r.AskVariablesOnLaunch,
			Limit:                r.AskLimitOnLaunch,
			Tags:                 r.AskTagsOnLaunch,
			SkipTags:             r.AskSkipTagsOnLaunch,
			JobType:              r.AskJobTypeOnLaunch,
			Verbosity:            r.AskVerbosityOnLaunch,
			Inventory:            r.AskInventoryOnLaunch,
			Credential:           r.AskCredentialOnLaunch,
			ExecutionEnvironment: r.AskExecutionEnvironmentOnLaunch,
			Forks:                r.AskForksOnLaunch,
			Timeout:              r.AskTimeoutOnLaunch,
		},
		Created: r.Created, Modified: r.Modified, CreatedByID: r.CreatedByID, ModifiedByID: r.ModifiedByID,
	}
}
