package jobtemplate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/store/db"
)

// job 的 launch_type，值同 AWX。
const (
	LaunchManual   = "manual"
	LaunchRelaunch = "relaunch"
)

// Launch 是準備好、還沒啟動的 job，以 PrepareLaunch 或 PrepareRelaunch 建立。使用的物件都已經在交易中鎖住，
// 呼叫端檢查權限之後以 Run 啟動。
type Launch struct {
	s  *Service
	tx pgx.Tx

	// Template 是鎖住後的 job template；relaunch 而 job template 已經刪除時是 nil。
	Template *Template
	// Prompts 是採用的值，Ignored 是因為沒有開放而忽略的欄位（API 的名稱）。
	Prompts Prompts
	Ignored []string
	// Unprompted 表示有現在已經不開放的欄位，只在 relaunch 時可能為 true（需要 change_job_template）。
	Unprompted bool
	// Options 與 Credentials 是 job 要使用的內容。
	Options     Options
	Credentials []int64

	launchType        string
	name, description string
	organizationID    *int64
	templateCreds     []int64
	provided          []int64 // 請求中完整的 credential 清單，nil 表示沒有提供
	creds             map[int64]loaded
	project           *project.Project
}

// holdForLaunch 依序鎖住 job 的組織 orgID 與使用的物件。組織要先鎖：建立 job 時的外鍵也會鎖住它，與刪除組織的順序相反會
// deadlock。project 使用 FOR UPDATE：可能要啟動它的 update。
func (s *Service) holdForLaunch(ctx context.Context, tx pgx.Tx, orgID *int64, o Options, creds []int64) (*project.Project, error) {
	if orgID != nil { // 剛被刪除時，由之後鎖住的物件回報
		if _, err := db.New(tx).KeyShareOrganization(ctx, *orgID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if err := s.HoldCredentials(ctx, tx, "credentials", creds...); err != nil {
		return nil, err
	}
	q := db.New(tx)
	if o.EnvironmentID != nil {
		if _, err := q.KeyShareExecutionEnvironment(ctx, *o.EnvironmentID); err != nil {
			return nil, missing(err, "execution_environment", *o.EnvironmentID)
		}
	}
	var p *project.Project
	if o.ProjectID != nil {
		v, err := s.projects.Lock(ctx, tx, *o.ProjectID, project.Changes{})
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			p = &v
		}
	}
	if o.InventoryID != nil {
		if _, err := q.KeyShareInventory(ctx, *o.InventoryID); err != nil {
			return nil, missing(err, "inventory", *o.InventoryID)
		}
	}
	return p, nil
}

// PrepareLaunch 在交易 tx 中準備以 p 啟動 job template。不存在時回傳 core.ErrNotFound。
func (s *Service) PrepareLaunch(ctx context.Context, tx pgx.Tx, id int64, p Prompts) (*Launch, error) {
	return s.prepare(ctx, tx, id, p, false)
}

func (s *Service) prepare(ctx context.Context, tx pgx.Tx, id int64, p Prompts, relaunch bool) (*Launch, error) {
	q := db.New(tx)
	if err := s.keys.Hold(ctx, tx); err != nil {
		return nil, err
	}
	// 先以還沒鎖住的內容鎖住使用的物件，順序才與刪除它們時相同；鎖住 job template 之後不同時再鎖一次。
	row, err := q.GetJobTemplate(ctx, id)
	if err != nil {
		return nil, notFound(err)
	}
	l, err := s.accept(ctx, tx, convert(row), p, relaunch)
	if err != nil {
		return nil, err
	}
	if l.project, err = s.holdForLaunch(ctx, tx, l.organizationID, l.Options, l.Credentials); err != nil {
		return nil, err
	}
	if row, err = q.ShareJobTemplate(ctx, id); err != nil {
		return nil, notFound(err)
	}
	locked, err := s.accept(ctx, tx, convert(row), p, relaunch)
	if err != nil {
		return nil, err
	}
	locked.project = l.project
	if !reflect.DeepEqual(l.Options, locked.Options) || !slices.Equal(l.Credentials, locked.Credentials) {
		if locked.project, err = s.holdForLaunch(ctx, tx, locked.organizationID, locked.Options, locked.Credentials); err != nil {
			return nil, err
		}
	}
	return locked, nil
}

// accept 決定採用 p 中的哪些值，規則同 AWX：與 job template 相同的視為沒有提供，沒有開放的忽略。relaunch 為 true 時一律
// 採用（值是之前接受過的），credential 只有原本加入的。
func (s *Service) accept(ctx context.Context, tx pgx.Tx, t Template, p Prompts, relaunch bool) (*Launch, error) {
	l := &Launch{
		s: s, tx: tx, Template: &t, Options: t.Options, launchType: LaunchManual,
		name: t.Name, description: t.Description, organizationID: &t.OrganizationID,
	}
	if relaunch {
		l.launchType = LaunchRelaunch
	}
	ids, err := templateCredentials(ctx, db.New(tx), t.ID)
	if err != nil {
		return nil, err
	}
	l.templateCreds = ids[t.ID]
	l.Credentials = l.templateCreds
	// ok 回報 name 的值是否採用。
	ok := func(name string, asked bool) bool {
		switch {
		case asked:
		case relaunch:
			l.Unprompted = true
		default:
			l.Ignored = append(l.Ignored, name)
			return false
		}
		return true
	}
	if len(p.ExtraVars) > 0 && ok("extra_vars", t.Variables) {
		vars, err := inventory.ParseVariables(t.ExtraVars)
		if err != nil {
			return nil, core.FieldError("extra_vars", err.Error())
		}
		maps.Copy(vars, p.ExtraVars)
		merged, err := json.Marshal(vars)
		if err != nil {
			return nil, err
		}
		l.Options.ExtraVars, l.Prompts.ExtraVars = string(merged), p.ExtraVars
	}
	if p.InventoryID != nil && !same(t.InventoryID, p.InventoryID) && ok("inventory", t.Inventory) {
		l.Options.InventoryID, l.Prompts.InventoryID = p.InventoryID, p.InventoryID
	}
	if p.EnvironmentID != nil && !same(t.EnvironmentID, p.EnvironmentID) && ok("execution_environment", t.ExecutionEnvironment) {
		l.Options.EnvironmentID, l.Prompts.EnvironmentID = p.EnvironmentID, p.EnvironmentID
	}
	prompt(&l.Options.SCMBranch, &l.Prompts.SCMBranch, p.SCMBranch, t.Ask.SCMBranch, "scm_branch", ok)
	prompt(&l.Options.Limit, &l.Prompts.Limit, p.Limit, t.Ask.Limit, "limit", ok)
	prompt(&l.Options.JobTags, &l.Prompts.JobTags, p.JobTags, t.Tags, "job_tags", ok)
	prompt(&l.Options.SkipTags, &l.Prompts.SkipTags, p.SkipTags, t.Ask.SkipTags, "skip_tags", ok)
	prompt(&l.Options.JobType, &l.Prompts.JobType, p.JobType, t.Ask.JobType, "job_type", ok)
	prompt(&l.Options.Verbosity, &l.Prompts.Verbosity, p.Verbosity, t.Ask.Verbosity, "verbosity", ok)
	prompt(&l.Options.DiffMode, &l.Prompts.DiffMode, p.DiffMode, t.Ask.DiffMode, "diff_mode", ok)
	prompt(&l.Options.Forks, &l.Prompts.Forks, p.Forks, t.Ask.Forks, "forks", ok)
	prompt(&l.Options.Timeout, &l.Prompts.Timeout, p.Timeout, t.Ask.Timeout, "timeout", ok)

	added := []int64{}
	for _, id := range p.Credentials {
		if !slices.Contains(l.templateCreds, id) && !slices.Contains(added, id) {
			added = append(added, id)
		}
	}
	slices.Sort(added)
	if p.Credentials != nil && !relaunch {
		l.provided = p.Credentials
	}
	if l.creds, err = loadCredentials(ctx, s.creds.WithTx(tx), slices.Concat(l.templateCreds, added)); err != nil {
		return nil, err
	}
	if len(added) > 0 && ok("credentials", t.Credential) {
		l.Prompts.Credentials = added
		l.Credentials = nil
		for _, id := range l.templateCreds { // 同類型的由提供的取代
			if !slices.ContainsFunc(added, func(a int64) bool { return l.creds[a].slot == l.creds[id].slot }) {
				l.Credentials = append(l.Credentials, id)
			}
		}
		l.Credentials = append(l.Credentials, added...)
		slices.Sort(l.Credentials)
	}
	return l, nil
}

func same(a, b *int64) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// prompt 在提供的值 v 與目前的 dst 不同而且可以使用時，把它寫入 dst 與 accepted。
func prompt[T comparable](dst *T, accepted **T, v *T, asked bool, name string, ok func(string, bool) bool) {
	if v != nil && *v != *dst && ok(name, asked) {
		*dst, *accepted = *v, v
	}
}

// PrepareRelaunch 在交易 tx 中準備重新執行 j：job template 還在時是它目前的內容加上 j 啟動時提供的值，已經刪除時複製 j。
// failedHosts 為 true 時只執行上一次失敗與連不到的 host。
func (s *Service) PrepareRelaunch(ctx context.Context, tx pgx.Tx, j Job, failedHosts bool) (*Launch, error) {
	var limit *string
	var names []string
	if failedHosts {
		if !j.Status.Done() {
			return nil, core.FieldError("hosts", fmt.Sprintf("Wait until job finishes before retrying on %s hosts.", "failed"))
		}
		counts, err := db.New(tx).CountJobHosts(ctx, j.ID)
		if err != nil {
			return nil, err
		}
		if counts.Total == 0 {
			return nil, core.FieldError("hosts", fmt.Sprintf("Cannot retry on %s hosts, playbook stats not available.", "failed"))
		}
		names, err = db.New(tx).ListFailedJobHosts(ctx, j.ID)
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			return nil, core.FieldError("hosts", fmt.Sprintf("Cannot relaunch because previous job had 0 %s hosts.", "failed"))
		}
		if i := slices.IndexFunc(names, isPattern); i >= 0 {
			return nil, patternError(names[i])
		}
		limit = new(strings.Join(names, ","))
	}
	var l *Launch
	var err error
	if j.TemplateID != nil {
		l, err = s.prepare(ctx, tx, *j.TemplateID, j.Prompts, true)
	} else {
		l, err = s.copyJob(ctx, tx, j)
	}
	if err != nil {
		return nil, err
	}
	if limit != nil { // 不是使用者提供的值，不放進 Prompts
		// 失敗的 host 來自 j 的範圍，job template 之後改變的 limit 可能已經排除它們。
		if l.Template != nil && !l.Template.Ask.Limit && l.Options.Limit != j.Limit {
			l.Unprompted = true
		}
		l.Options.Limit = *limit
		if l.Options.InventoryID != nil { // add_host 加入的 host 可能與 group 同名
			groups, err := db.New(tx).ListGroupsNamed(ctx, db.ListGroupsNamedParams{InventoryID: *l.Options.InventoryID, Names: names})
			if err != nil {
				return nil, err
			}
			if len(groups) > 0 {
				return nil, patternError(groups[0])
			}
		}
	}
	return l, nil
}

func patternError(name string) error {
	return core.FieldError("hosts", fmt.Sprintf("Cannot retry on %s hosts, the host name %q would be interpreted as a pattern.", "failed", name))
}

// isPattern 回報 host 的名稱放在 limit 中時會不會被 ansible 當作 pattern，選到其他的 host。名稱來自執行端回報的結果，也
// 可能是 add_host 加入的。
func isPattern(name string) bool {
	if name == "" || name == "all" || name == "ungrouped" || strings.ContainsAny(name, ",*?[]") || strings.ContainsAny(name[:1], "!&~@") ||
		strings.ContainsFunc(name, unicode.IsSpace) {
		return true
	}
	if strings.Contains(name, ":") { // pattern 的分隔字元，IPv6 位址除外
		_, err := netip.ParseAddr(name)
		return err != nil
	}
	return false
}

func (s *Service) copyJob(ctx context.Context, tx pgx.Tx, j Job) (*Launch, error) {
	if err := s.keys.Hold(ctx, tx); err != nil {
		return nil, err
	}
	l := &Launch{
		s: s, tx: tx, Options: j.Options, Prompts: j.Prompts, Credentials: j.Credentials, launchType: LaunchRelaunch,
		name: j.Name, description: j.Description, organizationID: j.OrganizationID,
	}
	if int(j.CredentialCount) != len(j.Credentials) {
		return nil, core.FieldError("credentials", "A credential used by this job has been deleted.")
	}
	var err error
	if l.project, err = s.holdForLaunch(ctx, tx, l.organizationID, l.Options, l.Credentials); err != nil {
		return nil, err
	}
	l.creds, err = loadCredentials(ctx, s.creds.WithTx(tx), l.Credentials)
	return l, err
}

// AddedCredentials 回傳不在 job template 中的 credential，啟動者要有它們的使用權限。
func (l *Launch) AddedCredentials() []int64 {
	var out []int64
	for _, id := range l.Credentials {
		if l.Template == nil || !slices.Contains(l.templateCreds, id) {
			out = append(out, id)
		}
	}
	return out
}

// Passwords 回傳啟動之前要輸入的密碼的名稱。
func (l *Launch) Passwords() ([]string, error) {
	var out []string
	for _, id := range l.Credentials {
		names, err := l.creds[id].Prompts(l.creds[id].typ)
		if err != nil {
			return nil, err
		}
		out = append(out, slices.Collect(maps.Keys(names))...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// 訊息同 AWX。
const (
	missingRevision = "Missing a revision to run due to failed project update."
	requiredProject = "A project is required to run a job."
)

// Run 檢查內容並啟動 job，passwords 是啟動時輸入的密碼（名稱 → 值）。內容不合格時回傳 *core.ValidationError，組織的 host
// 數超過 max_hosts 時回傳 *inventory.HostLimitError。
func (l *Launch) Run(ctx context.Context, actor *int64, passwords map[string]string) (Job, error) {
	waitFor, used, err := l.check(ctx, passwords)
	if err != nil {
		return Job{}, err
	}
	j, err := job.Create(ctx, l.tx, actor, job.Params{
		Type: job.TypeJob, Name: l.name, Description: l.description, LaunchType: l.launchType, OrganizationID: l.organizationID,
	})
	if err != nil {
		return Job{}, err
	}
	prompts, err := json.Marshal(l.Prompts)
	if err != nil {
		return Job{}, err
	}
	var templateID *int64
	if l.Template != nil {
		templateID = &l.Template.ID
	}
	q, o := db.New(l.tx), l.Options
	if err := q.CreateJob(ctx, db.CreateJobParams{
		ID: j.ID, JobTemplateID: templateID, JobType: o.JobType, InventoryID: o.InventoryID, ProjectID: o.ProjectID, Playbook: o.Playbook,
		ScmBranch: o.SCMBranch, RequestedEnvironmentID: o.EnvironmentID, Forks: o.Forks, HostLimit: o.Limit, Verbosity: o.Verbosity,
		ExtraVars: o.ExtraVars, JobTags: o.JobTags, SkipTags: o.SkipTags, StartAtTask: o.StartAtTask, ForceHandlers: o.ForceHandlers,
		BecomeEnabled: o.BecomeEnabled, DiffMode: o.DiffMode, AllowSimultaneous: o.AllowSimultaneous, Timeout: o.Timeout,
		Prompts: prompts, CredentialCount: int32(len(l.Credentials)), //nolint:gosec // G115：每種類型只有一個，數量很小
	}); err != nil {
		return Job{}, err
	}
	if len(l.Credentials) > 0 {
		if err := q.AddJobCredentials(ctx, db.AddJobCredentialsParams{JobID: j.ID, CredentialIds: l.Credentials}); err != nil {
			return Job{}, err
		}
	}
	if err := job.SavePasswords(ctx, l.tx, l.s.keys, j.ID, used); err != nil {
		return Job{}, err
	}
	if waitFor != nil {
		err = job.DependOn(ctx, l.tx, j.ID, *waitFor)
	} else {
		err = l.s.projects.DependOnUpdate(ctx, l.tx, actor, l.project.ID, j.ID)
	}
	if err != nil {
		return Job{}, err
	}
	if o.SCMBranch != "" && o.SCMBranch != l.project.SCMBranch {
		u, err := l.s.projects.Sync(ctx, l.tx, actor, *l.project, o.SCMBranch, j.ID)
		if err != nil {
			return Job{}, err
		}
		if err := q.SetJobProjectUpdate(ctx, db.SetJobProjectUpdateParams{ID: j.ID, ProjectUpdateID: u.ID}); err != nil {
			return Job{}, err
		}
	}
	if err := job.Start(ctx, l.tx, j.ID); err != nil {
		return Job{}, err
	}
	out, err := getJob(ctx, l.tx, j.ID)
	if err != nil {
		return Job{}, err
	}
	return out, recordJob(ctx, l.tx, actor, audit.Create, out, jobValues(out))
}

// check 檢查能不能啟動。waitFor 是還沒有成功同步過的 project 要等待的 update，used 是需要的密碼。
func (l *Launch) check(ctx context.Context, passwords map[string]string) (waitFor *int64, used map[string]string, err error) {
	ve := &core.ValidationError{}
	switch l.project {
	case nil:
		ve.AddField("project", requiredProject)
	default:
		if waitFor, err = l.checkProject(ctx, ve); err != nil {
			return nil, nil, err
		}
		if b := l.Options.SCMBranch; b != "" && b != l.project.SCMBranch && !l.project.AllowOverride {
			ve.AddField("scm_branch", "Project does not allow override of branch.")
		}
	}
	if l.Options.InventoryID == nil {
		ve.AddField("resources_needed_to_start", "Job Template inventory is missing or undefined.")
	}
	forks, err := l.s.maxForks(ctx)
	if err != nil {
		return nil, nil, err
	}
	if l.Prompts.Forks == nil { // job template 的值在執行時以上限執行
		forks = 0
	}
	checkOptions(ve, l.Options, forks)
	if hasNUL(l.Prompts.ExtraVars) { // jsonb 不接受
		ve.AddField("extra_vars", "Null characters are not allowed.")
	}
	l.checkCredentials(ve)
	needed, err := l.Passwords()
	if err != nil {
		return nil, nil, err
	}
	used = map[string]string{}
	for _, name := range needed {
		if passwords[name] == "" {
			ve.AddField("passwords_needed_to_start", name)
			continue
		}
		used[name] = passwords[name]
	}
	if err := ve.Err(); err != nil {
		return nil, nil, err
	}
	return waitFor, used, l.checkHostLimit(ctx)
}

// hasNUL 回報 JSON 的值 v 中有沒有含有 NUL 的字串。
func hasNUL(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case []any:
		return slices.ContainsFunc(v, hasNUL)
	case map[string]any:
		for k, x := range v {
			if strings.ContainsRune(k, 0) || hasNUL(x) {
				return true
			}
		}
	}
	return false
}

// checkProject 檢查 project 有沒有可以使用的內容（ADR 0053）。
func (l *Launch) checkProject(ctx context.Context, ve *core.ValidationError) (waitFor *int64, err error) {
	if l.project.SCMUpdateOnLaunch {
		return nil, nil // 由相依的 update 決定
	}
	last, err := project.LatestUpdate(ctx, l.tx, l.project.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	switch {
	case l.project.SCMRevision == "" && last.ID != 0 && !last.Status.Done():
		return &last.ID, nil
	case l.project.SCMRevision == "", last.Status == job.Failed, last.Status == job.Error:
		ve.AddField("playbook", missingRevision)
	}
	return nil, nil
}

func (l *Launch) checkCredentials(ve *core.ValidationError) {
	seen := map[any]bool{}
	for _, id := range l.Credentials {
		c := l.creds[id]
		if !c.typ.ForJobs() {
			ve.AddField("credentials", fmt.Sprintf("Cannot assign a Credential of kind `%s`", c.typ.Kind))
		}
		if seen[c.slot] {
			ve.AddField("credentials", fmt.Sprintf("Cannot assign multiple %s credentials.", c.slot.Label(c.typ)))
		}
		seen[c.slot] = true
	}
	if l.provided == nil {
		return
	}
	var removed []int64
	for _, id := range l.templateCreds {
		if !slices.Contains(l.provided, id) {
			removed = append(removed, id)
		}
	}
	names := make([]string, len(removed))
	for i, id := range removed {
		names[i] = l.creds[id].Name
	}
	for _, id := range removed {
		c := l.creds[id]
		if !slices.ContainsFunc(l.provided, func(p int64) bool { return l.creds[p].slot == c.slot }) {
			ve.AddField("credentials", fmt.Sprintf("Removing %s credential at launch time without replacement is not supported. "+
				"Provided list lacked credential(s): %s.", c.slot.Label(c.typ), strings.Join(names, ", ")))
		}
	}
}

func (l *Launch) checkHostLimit(ctx context.Context) error {
	return inventory.CheckHostLimit(ctx, l.tx, *l.Options.InventoryID)
}
