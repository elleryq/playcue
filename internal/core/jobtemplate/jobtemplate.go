package jobtemplate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// 欄位的長度上限，同 AWX。
const (
	MaxName     = 512
	MaxPlaybook = 1024
	MaxTags     = 1024
	MaxBranch   = project.MaxBranch
)

// job_type 的值。
const (
	TypeRun   = "run"
	TypeCheck = "check"
)

// Template 是一個 job template。OrganizationID 是 project 的組織，由 Create 與 Update 決定。
type Template struct {
	ID             int64  `db:"id"`
	Name           string `db:"name"`
	Description    string `db:"description"`
	OrganizationID int64  `db:"organization_id"`
	Options
	Ask
	Created      time.Time `db:"created"`
	Modified     time.Time `db:"modified"`
	CreatedByID  *int64    `db:"created_by_id"`
	ModifiedByID *int64    `db:"modified_by_id"`
}

// WithJobs 是 job template 與它的 job 的 id。
type WithJobs struct {
	Template
	// CurrentJobID 是最新的還沒結束的 job，LastJobID 是最近結束的；沒有時是 nil。
	CurrentJobID *int64 `db:"current_job_id"`
	LastJobID    *int64 `db:"last_job_id"`
}

const columns = "{t}.id, {t}.name, {t}.description, {t}.organization_id, " + optionColumns + ", " + askColumns +
	", {t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id, " +
	currentJob + " AS current_job_id, " + lastJob + " AS last_job_id"

var auditSchema = audit.Define(audit.TypeJobTemplate, append([]audit.Field[Template]{
	{Name: "name", Get: func(t Template) any { return t.Name }},
	{Name: "description", Get: func(t Template) any { return t.Description }},
	{Name: "organization", Get: func(t Template) any { return t.OrganizationID }},
}, optionAudit()...))

func init() { identity.OnDeleteOrganization(deleteOfOrganization) }

// Changes 是要修改的欄位，nil 表示不修改。
type Changes struct {
	Name, Description *string
	Options           OptionChanges
	Ask               AskChanges
}

// Apply 回傳套用變更後的 t。
func (ch Changes) Apply(t Template) Template {
	set(&t.Name, ch.Name)
	set(&t.Description, ch.Description)
	ch.Options.apply(&t.Options)
	ch.Ask.apply(&t.Ask)
	return t
}

// Harmless 回報把 cur 改為 next 是否只影響不能取得 credential 內容的欄位（ADR 0053）。不是時，另外需要 project、
// inventory 與每個 credential 的使用權限，否則能修改 job template 的人可以改用自己的內容讀出 credential。
func Harmless(cur, next Template) bool {
	for _, t := range []*Template{&cur, &next} {
		t.Name, t.Description, t.Modified, t.ModifiedByID = "", "", time.Time{}, nil
		t.Options.Forks, t.Options.Limit, t.Options.Verbosity, t.Options.Timeout = 0, "", 0, 0
		t.JobTags, t.Options.SkipTags, t.ForceHandlers, t.Options.DiffMode = "", "", false, false
		t.Ask.Forks, t.Ask.Limit, t.Ask.Verbosity, t.Ask.Timeout = false, false, false, false
		t.Tags, t.Ask.SkipTags, t.Ask.DiffMode = false, false, false
	}
	a, b := auditSchema.Values(cur), auditSchema.Values(next)
	return len(a) == len(b) && len(auditSchema.Diff(cur, next)) == 0
}

// Service 存取 job template 與 job，可以同時在多個 goroutine 中使用。寫入的方法的 actor 與稽核紀錄同
// identity.Service。
type Service struct {
	conn     store.Conn
	keys     *secret.Keyring
	creds    *credential.Service
	projects *project.Service
	settings *settings.Store
}

// New 建立 Service。
func New(conn store.Conn, keys *secret.Keyring, st *settings.Store) *Service {
	return &Service{conn: conn, keys: keys, creds: credential.New(conn, keys), projects: project.New(conn), settings: st}
}

// List 回傳符合查詢（以 Schema 組成）的一頁 job template。
func (s *Service) List(ctx context.Context, q *query.Query, limit, offset int) ([]WithJobs, error) {
	return store.List[WithJobs](ctx, s.conn, q, columns, limit, offset)
}

// Count 回傳符合查詢的 job template 數。
func (s *Service) Count(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

// ByID 回傳 ids 中存在的 job template。
func (s *Service) ByID(ctx context.Context, ids []int64) (map[int64]WithJobs, error) {
	out := map[int64]WithJobs{}
	if len(ids) == 0 {
		return out, nil
	}
	q := query.New(Schema)
	q.And(query.SQL(func(arg func(any) string, t string) string { return t + ".id = ANY (" + arg(ids) + "::bigint[])" }))
	items, err := s.List(ctx, q, -1, 0)
	for _, t := range items {
		out[t.ID] = t
	}
	return out, err
}

// RecentJob 是 job template 最近的 job。
type RecentJob struct {
	ID         int64
	Status     job.Status
	Finished   *time.Time
	CanceledOn *time.Time
}

// RecentJobs 回傳每個 job template 最近的 10 個 job，新的在前。
func (s *Service) RecentJobs(ctx context.Context, ids []int64) (map[int64][]RecentJob, error) {
	rows, err := db.New(s.conn).ListRecentJobs(ctx, ids)
	out := map[int64][]RecentJob{}
	for _, r := range rows {
		out[r.JobTemplateID] = append(out[r.JobTemplateID], RecentJob{r.ID, job.Status(r.Status), r.Finished, r.CanceledOn})
	}
	return out, err
}

// Credentials 回傳每個 job template 的 credential 的 id。
func (s *Service) Credentials(ctx context.Context, ids []int64) (map[int64][]int64, error) {
	return templateCredentials(ctx, db.New(s.conn), ids...)
}

// LockedCredentials 在交易 tx 中回傳 t 的 credential 的 id。t 是 Lock 的結果，所以之後不會增加。
func (s *Service) LockedCredentials(ctx context.Context, tx pgx.Tx, t Template) ([]int64, error) {
	ids, err := templateCredentials(ctx, db.New(tx), t.ID)
	return ids[t.ID], err
}

func templateCredentials(ctx context.Context, q *db.Queries, ids ...int64) (map[int64][]int64, error) {
	rows, err := q.ListTemplateCredentials(ctx, ids)
	out := map[int64][]int64{}
	for _, r := range rows {
		out[r.JobTemplateID] = append(out[r.JobTemplateID], r.CredentialID)
	}
	return out, err
}

// Hold 在交易 tx 中擋住 o 使用的 execution environment、project 與 inventory 被修改或刪除，並回傳 project。不存在時回傳
// 欄位錯誤，沒有指定 project 時 project 是 nil。
func (s *Service) Hold(ctx context.Context, tx pgx.Tx, o Options) (*db.Project, error) {
	q := db.New(tx)
	if o.EnvironmentID != nil {
		if _, err := q.KeyShareExecutionEnvironment(ctx, *o.EnvironmentID); err != nil {
			return nil, missing(err, "execution_environment", *o.EnvironmentID)
		}
	}
	var p *db.Project
	if o.ProjectID != nil {
		row, err := q.HoldProject(ctx, *o.ProjectID)
		if err != nil {
			return nil, missing(err, "project", *o.ProjectID)
		}
		p = &row
	}
	if o.InventoryID != nil {
		if _, err := q.KeyShareInventory(ctx, *o.InventoryID); err != nil {
			return nil, missing(err, "inventory", *o.InventoryID)
		}
	}
	return p, nil
}

// Create 在交易 tx 中建立 t 描述的 job template；t 的 ID、組織與時間欄位會被忽略。
func (s *Service) Create(ctx context.Context, tx pgx.Tx, actor *int64, t Template) (Template, error) {
	if err := s.validate(ctx, nil, t); err != nil {
		return Template{}, err
	}
	p, err := s.Hold(ctx, tx, t.Options)
	if err != nil {
		return Template{}, err
	}
	if err := checkContent(nil, t, p); err != nil {
		return Template{}, err
	}
	t.OrganizationID = p.OrganizationID
	row, err := db.New(tx).CreateJobTemplate(ctx, createParams(t, actor))
	if err != nil {
		return Template{}, constraintError(err)
	}
	out := convert(row)
	return out, record(ctx, tx, actor, audit.Create, out, nil, auditSchema.Values(out))
}

// Lock 在交易 tx 中鎖住 job template 與修改前後使用的物件，並回傳最新的內容，給之後的 Update（以相同的 ch）、
// AddCredential、RemoveCredential 或 Delete 使用。不存在時回傳 core.ErrNotFound。
func (s *Service) Lock(ctx context.Context, tx pgx.Tx, id int64, ch Changes) (Template, error) {
	q := db.New(tx)
	row, err := q.GetJobTemplate(ctx, id)
	if err != nil {
		return Template{}, notFound(err)
	}
	// 先鎖住使用的物件，順序才與刪除 project 等相同。鎖住之後不同時再鎖一次，只在同時修改時發生。
	seen := ch.Apply(convert(row))
	if _, err := s.Hold(ctx, tx, seen.Options); err != nil {
		return Template{}, err
	}
	if row, err = q.LockJobTemplate(ctx, id); err != nil {
		return Template{}, notFound(err)
	}
	return convert(row), nil
}

// Update 對 cur 套用 ch。cur 必須是在交易 tx 中以相同的 ch 呼叫 Lock 的結果。
func (s *Service) Update(ctx context.Context, tx pgx.Tx, actor *int64, cur Template, ch Changes) (Template, error) {
	next := ch.Apply(cur)
	if err := s.validate(ctx, &cur, next); err != nil {
		return Template{}, err
	}
	p, err := s.Hold(ctx, tx, next.Options)
	if err != nil {
		return Template{}, err
	}
	if err := checkContent(&cur, next, p); err != nil {
		return Template{}, err
	}
	next.OrganizationID = p.OrganizationID
	row, err := db.New(tx).UpdateJobTemplate(ctx, updateParams(next, actor))
	if err != nil {
		return Template{}, constraintError(err)
	}
	out := convert(row)
	changes := auditSchema.Diff(cur, out)
	if len(changes) == 0 {
		return out, nil
	}
	orgs := []int64{cur.OrganizationID}
	if out.OrganizationID != cur.OrganizationID {
		orgs = append(orgs, out.OrganizationID)
	}
	return out, record(ctx, tx, actor, audit.Update, out, nil, changes, orgs...)
}

// Delete 刪除 t，它的 job 保留。t 必須是在交易 tx 中呼叫 Lock 的結果。有還沒結束的 job 時回傳 *core.ActiveJobsError。
func (s *Service) Delete(ctx context.Context, tx pgx.Tx, actor *int64, t Template) error {
	return remove(ctx, tx, actor, t)
}

func remove(ctx context.Context, tx pgx.Tx, actor *int64, t Template) error {
	q := db.New(tx)
	active, err := q.ListActiveTemplateJobs(ctx, t.ID)
	if err != nil {
		return err
	}
	if len(active) > 0 {
		return core.JobsActive(audit.TypeJob, active)
	}
	if _, err := q.DeleteJobTemplate(ctx, t.ID); err != nil {
		return err
	}
	return record(ctx, tx, actor, audit.Delete, t, nil, auditSchema.Values(t))
}

// deleteOfOrganization 刪除組織下的 job template 並記錄，見 identity.OnDeleteOrganization。
func deleteOfOrganization(ctx context.Context, tx pgx.Tx, actor *int64, orgID int64) error {
	q := db.New(tx)
	active, err := q.ListActiveOrganizationJobs(ctx, orgID)
	if err != nil {
		return err
	}
	if len(active) > 0 {
		return core.JobsActive(audit.TypeJob, active)
	}
	rows, err := q.LockOrganizationJobTemplates(ctx, orgID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := remove(ctx, tx, actor, convert(row)); err != nil {
			return err
		}
	}
	return nil
}

// HoldCredentials 在交易 tx 中擋住 ids 的 credential 被刪除，在鎖住其他物件之前呼叫。不存在時回傳 field 的欄位錯誤。
func (s *Service) HoldCredentials(ctx context.Context, tx pgx.Tx, field string, ids ...int64) error {
	if len(ids) == 0 {
		return nil
	}
	found, err := db.New(tx).KeyShareCredentials(ctx, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !slices.Contains(found, id) {
			return missing(pgx.ErrNoRows, field, id)
		}
	}
	return nil
}

// AddCredential 把 credential 加入 t，已經加入時不做任何事。t 是 Lock 的結果，在它之前要先呼叫 HoldCredentials。
func (s *Service) AddCredential(ctx context.Context, tx pgx.Tx, actor *int64, t Template, id int64) error {
	q := db.New(tx)
	ids, err := templateCredentials(ctx, q, t.ID)
	if err != nil || slices.Contains(ids[t.ID], id) {
		return err
	}
	creds, err := loadCredentials(ctx, s.creds.WithTx(tx), append(ids[t.ID], id))
	if err != nil {
		return err
	}
	c := creds[id]
	if !c.typ.ForJobs() {
		return core.NonFieldError(fmt.Sprintf("Cannot assign a Credential of kind `%s`.", c.typ.Kind))
	}
	for other, o := range creds {
		if other != id && o.slot == c.slot {
			return core.NonFieldError(fmt.Sprintf("Cannot assign multiple %s credentials.", c.slot.Label(c.typ)))
		}
	}
	if _, err := q.AddTemplateCredential(ctx, db.AddTemplateCredentialParams{JobTemplateID: t.ID, CredentialID: id}); err != nil {
		return err
	}
	return record(ctx, tx, actor, audit.Associate, t, &audit.Object{Type: audit.TypeCredential, ID: id, Name: c.Name}, nil)
}

// RemoveCredential 從 t 移除 credential，沒有加入時不做任何事。t 是 Lock 的結果。
func (s *Service) RemoveCredential(ctx context.Context, tx pgx.Tx, actor *int64, t Template, id int64) error {
	n, err := db.New(tx).RemoveTemplateCredential(ctx, db.RemoveTemplateCredentialParams{JobTemplateID: t.ID, CredentialID: id})
	if err != nil || n == 0 {
		return err
	}
	creds, err := loadCredentials(ctx, s.creds.WithTx(tx), []int64{id})
	if err != nil {
		return err
	}
	return record(ctx, tx, actor, audit.Disassociate, t, &audit.Object{Type: audit.TypeCredential, ID: id, Name: creds[id].Name}, nil)
}

// loaded 是 credential 與它的類型。
type loaded struct {
	credential.Credential
	typ  credential.Type
	slot credential.Slot
}

func loadCredentials(ctx context.Context, svc *credential.Service, ids []int64) (map[int64]loaded, error) {
	out := map[int64]loaded{}
	if len(ids) == 0 {
		return out, nil
	}
	types, err := svc.ListTypes(ctx, query.New(credential.TypeSchema), -1, 0)
	if err != nil {
		return nil, err
	}
	byID := map[int64]credential.Type{}
	for _, t := range types {
		byID[t.ID] = t
	}
	q := query.New(credential.Schema)
	q.And(query.SQL(func(arg func(any) string, t string) string { return t + ".id = ANY (" + arg(ids) + "::bigint[])" }))
	items, err := svc.List(ctx, q, -1, 0)
	if err != nil {
		return nil, err
	}
	for _, c := range items {
		l := loaded{Credential: c, typ: byID[c.CredentialTypeID]}
		if l.slot, err = c.Slot(l.typ); err != nil {
			return nil, err
		}
		out[c.ID] = l
	}
	return out, nil
}

// PasswordsNeeded 回傳執行時使用 ids 的 credential 之前要輸入的密碼的名稱，依 credential 分組。
func (s *Service) PasswordsNeeded(ctx context.Context, ids []int64) (map[int64][]string, error) {
	creds, err := loadCredentials(ctx, s.creds, ids)
	if err != nil {
		return nil, err
	}
	out := map[int64][]string{}
	for id, c := range creds {
		names, err := c.Prompts(c.typ)
		if err != nil {
			return nil, err
		}
		out[id] = slices.Sorted(maps.Keys(names))
	}
	return out, nil
}

// record 記錄 t 的變更；沒有指定 orgs 時使用 t 的組織。
func record(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, t Template, related *audit.Object, changes audit.Changes, orgs ...int64) error {
	if len(orgs) == 0 {
		orgs = []int64{t.OrganizationID}
	}
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeJobTemplate, ID: t.ID, Name: t.Name}, Related: related,
		Organizations: orgs, Changes: changes,
	})
}

// validate 檢查 t 本身的欄位；cur 是修改之前的內容，建立時是 nil。
func (s *Service) validate(ctx context.Context, cur *Template, t Template) error {
	ve := &core.ValidationError{}
	for _, f := range []struct {
		name, value string
		limit       int
	}{
		{"name", t.Name, MaxName},
		{"description", t.Description, 0},
	} {
		checkText(ve, f.name, f.value, f.limit)
	}
	if t.Name == "" {
		ve.AddField("name", "This field may not be blank.")
	}
	maxForks, err := s.maxForks(ctx)
	if err != nil {
		return err
	}
	if cur != nil && cur.Options.Forks == t.Options.Forks { // 設定調低之後，仍然可以修改其他欄位
		maxForks = 0
	}
	checkOptions(ve, t.Options, maxForks)
	if t.InventoryID == nil && !t.Inventory {
		// 使用的 inventory 被刪除之後，仍然可以修改其他欄位。
		if cur == nil || cur.InventoryID != nil || cur.Inventory {
			ve.AddField("inventory", "You must either set a default value or ask to prompt on launch.")
		}
	}
	return ve.Err()
}

func (s *Service) maxForks(ctx context.Context) (int64, error) {
	v, err := s.settings.Get(ctx, settings.MaxForks)
	if err != nil {
		return 0, err
	}
	return v.Value.(int64), nil
}

// checkOptions 檢查 job template 與啟動時提供的欄位。maxForks 是 0 時不檢查。
func checkOptions(ve *core.ValidationError, o Options, maxForks int64) {
	checkText(ve, "playbook", o.Playbook, MaxPlaybook)
	checkText(ve, "scm_branch", o.SCMBranch, MaxBranch)
	checkText(ve, "limit", o.Limit, 0)
	if readsFile(o.Limit) {
		ve.AddField("limit", "Reading host patterns from a file (@) is not allowed.")
	}
	checkText(ve, "job_tags", o.JobTags, 0)
	checkText(ve, "skip_tags", o.SkipTags, MaxTags)
	checkText(ve, "start_at_task", o.StartAtTask, MaxTags)
	if o.JobType != TypeRun && o.JobType != TypeCheck {
		ve.AddField("job_type", fmt.Sprintf(`"%s" is not a valid choice.`, o.JobType))
	}
	if o.Verbosity < 0 || o.Verbosity > 5 {
		ve.AddField("verbosity", fmt.Sprintf(`"%d" is not a valid choice.`, o.Verbosity))
	}
	switch {
	case o.Forks < 0:
		ve.AddField("forks", "Ensure this value is greater than or equal to 0.")
	case maxForks > 0 && int64(o.Forks) > maxForks:
		ve.AddField("forks", fmt.Sprintf("Maximum number of forks (%d) exceeded.", maxForks))
	}
	if strings.ContainsRune(o.ExtraVars, 0) {
		ve.AddField("extra_vars", "Null characters are not allowed.")
	} else if _, err := inventory.ParseVariables(o.ExtraVars); err != nil {
		ve.AddField("extra_vars", err.Error())
	}
}

// readsFile 回報 limit 中有沒有以 @ 開頭的 pattern。ansible 會讀取它指的檔案，並在找不到 host 時印出內容，只能啟動 job 的人
// 可以藉此取得注入的 credential。ansible 切開 pattern 的規則不只一種，所以 @ 之前是任何可能的分隔字元時都拒絕。
func readsFile(limit string) bool {
	prev := ','
	for _, r := range limit {
		if r == '@' && (strings.ContainsRune(",:[]", prev) || unicode.IsSpace(prev) || unicode.IsControl(prev)) {
			return true
		}
		prev = r
	}
	return false
}

func checkText(ve *core.ValidationError, field, value string, limit int) {
	switch {
	case strings.ContainsRune(value, 0):
		ve.AddField(field, "Null characters are not allowed.")
	case limit > 0 && utf8.RuneCountInString(value) > limit:
		ve.AddField(field, fmt.Sprintf("Ensure this field has no more than %d characters.", limit))
	}
}

// checkContent 檢查 t 與它的 project p 是否相符，訊息同 AWX。
func checkContent(cur *Template, t Template, p *db.Project) error {
	switch {
	case p == nil:
		return core.FieldError("project", "This field is required.")
	case t.Playbook == "":
		return core.FieldError("playbook", "Must select playbook for project.")
	case !p.AllowOverride && !slices.Contains(p.PlaybookFiles, t.Playbook) &&
		// playbook 從 repo 移除之後，仍然可以修改其他欄位。
		(cur == nil || cur.Playbook != t.Playbook || cur.ProjectID == nil || *cur.ProjectID != p.ID):
		return core.FieldError("playbook", "Playbook not found for project.")
	case !p.AllowOverride && t.Options.SCMBranch != "":
		return core.FieldError("scm_branch", "Project does not allow overriding branch.")
	case !p.AllowOverride && t.Ask.SCMBranch:
		return core.FieldError("ask_scm_branch_on_launch", "Project does not allow overriding branch.")
	}
	return nil
}

func constraintError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch {
		case pgErr.ConstraintName == "job_templates_organization_id_name_key":
			return core.NonFieldError("Job template with this Name and Organization already exists.")
		case pgErr.Code == "23503" && core.IsActorConstraint(pgErr.ConstraintName):
			return fmt.Errorf("%w (%s)", core.ErrUnknownActor, pgErr.ConstraintName)
		}
	}
	return err
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrNotFound
	}
	return err
}

// missing 把關聯物件不存在轉成欄位錯誤。
func missing(err error, field string, id int64) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return core.FieldError(field, fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id))
	}
	return err
}
