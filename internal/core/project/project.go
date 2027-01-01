package project

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// 欄位的長度上限，同 AWX。
const (
	MaxURL     = 1024
	MaxBranch  = 256
	MaxRefspec = 1024
	maxName    = 512
)

// TypeGit 是唯一支援的 scm_type。
const TypeGit = "git"

// Settings 是同步原始碼的設定，project 與它的 update（啟動當時的值）都有。
type Settings struct {
	SCMType    string `db:"scm_type"`
	SCMURL     string `db:"scm_url"`
	SCMBranch  string `db:"scm_branch"`
	SCMRefspec string `db:"scm_refspec"`
	// SCMClean 只保留給 API 相容：每次取得的都是全新的內容。
	SCMClean bool `db:"scm_clean"`
	// SCMDeleteOnUpdate 為 true 時重新安裝 requirements.yml 的內容，並取代既有的快照。
	SCMDeleteOnUpdate bool   `db:"scm_delete_on_update"`
	CredentialID      *int64 `db:"credential_id"`
	// Timeout 是整個 update 的秒數，0 使用設定 DEFAULT_PROJECT_UPDATE_TIMEOUT。
	Timeout int32 `db:"timeout"`
}

// Project 是一個 project。
type Project struct {
	ID             int64  `db:"id"`
	Name           string `db:"name"`
	Description    string `db:"description"`
	OrganizationID int64  `db:"organization_id"`
	Settings
	SCMUpdateOnLaunch bool `db:"scm_update_on_launch"`
	// SCMUpdateCacheTimeout 是啟動 job 時，最近一次成功的 update 多少秒內不必重新同步。
	SCMUpdateCacheTimeout int32  `db:"scm_update_cache_timeout"`
	AllowOverride         bool   `db:"allow_override"`
	DefaultEnvironmentID  *int64 `db:"default_environment_id"`
	// SCMRevision 與 Requirements 是目前的快照的識別（見 snapshot.Key），沒有成功同步過時 SCMRevision 是空字串。
	SCMRevision  string    `db:"scm_revision"`
	Requirements string    `db:"requirements"`
	Created      time.Time `db:"created"`
	Modified     time.Time `db:"modified"`
	CreatedByID  *int64    `db:"created_by_id"`
	ModifiedByID *int64    `db:"modified_by_id"`
}

// WithUpdates 是 project 與它的 update 的 id。
type WithUpdates struct {
	Project
	// CurrentUpdateID 是最新的還沒結束的 update，LastUpdateID 是最近結束的；沒有時是 nil。
	CurrentUpdateID *int64 `db:"current_update_id"`
	LastUpdateID    *int64 `db:"last_update_id"`
}

const columns = "{t}.id, {t}.name, {t}.description, {t}.organization_id, {t}.scm_type, {t}.scm_url, {t}.scm_branch, {t}.scm_refspec, " +
	"{t}.scm_clean, {t}.scm_delete_on_update, {t}.credential_id, {t}.timeout, {t}.scm_update_on_launch, {t}.scm_update_cache_timeout, " +
	"{t}.allow_override, {t}.default_environment_id, {t}.scm_revision, {t}.requirements, {t}.created, {t}.modified, {t}.created_by_id, " +
	"{t}.modified_by_id, " + currentUpdate + " AS current_update_id, " + lastUpdate + " AS last_update_id"

var auditSchema = audit.Define(audit.TypeProject, []audit.Field[Project]{
	{Name: "name", Get: func(p Project) any { return p.Name }},
	{Name: "description", Get: func(p Project) any { return p.Description }},
	{Name: "organization", Get: func(p Project) any { return p.OrganizationID }},
	{Name: "scm_type", Get: func(p Project) any { return p.SCMType }},
	{Name: "scm_url", Get: func(p Project) any { return p.SCMURL }},
	{Name: "scm_branch", Get: func(p Project) any { return p.SCMBranch }},
	{Name: "scm_refspec", Get: func(p Project) any { return p.SCMRefspec }},
	{Name: "scm_clean", Get: func(p Project) any { return p.SCMClean }},
	{Name: "scm_delete_on_update", Get: func(p Project) any { return p.SCMDeleteOnUpdate }},
	{Name: "credential", Get: func(p Project) any { return p.CredentialID }},
	{Name: "timeout", Get: func(p Project) any { return p.Timeout }},
	{Name: "scm_update_on_launch", Get: func(p Project) any { return p.SCMUpdateOnLaunch }},
	{Name: "scm_update_cache_timeout", Get: func(p Project) any { return p.SCMUpdateCacheTimeout }},
	{Name: "allow_override", Get: func(p Project) any { return p.AllowOverride }},
	{Name: "default_environment", Get: func(p Project) any { return p.DefaultEnvironmentID }},
})

func init() { identity.OnDeleteOrganization(deleteOfOrganization) }

// Changes 是要修改的欄位，nil 表示不修改；Credential 與 DefaultEnvironment 指向 nil 時清除。
type Changes struct {
	Name, Description                              *string
	Organization                                   *int64
	SCMType, SCMURL, SCMBranch, SCMRefspec         *string
	SCMClean, SCMDeleteOnUpdate, SCMUpdateOnLaunch *bool
	AllowOverride                                  *bool
	Timeout, SCMUpdateCacheTimeout                 *int32
	Credential, DefaultEnvironment                 **int64
}

// Apply 回傳套用變更後的 p。
func (ch Changes) Apply(p Project) Project {
	set(&p.Name, ch.Name)
	set(&p.Description, ch.Description)
	set(&p.OrganizationID, ch.Organization)
	set(&p.SCMType, ch.SCMType)
	set(&p.SCMURL, ch.SCMURL)
	set(&p.SCMBranch, ch.SCMBranch)
	set(&p.SCMRefspec, ch.SCMRefspec)
	set(&p.SCMClean, ch.SCMClean)
	set(&p.SCMDeleteOnUpdate, ch.SCMDeleteOnUpdate)
	set(&p.SCMUpdateOnLaunch, ch.SCMUpdateOnLaunch)
	set(&p.AllowOverride, ch.AllowOverride)
	set(&p.Timeout, ch.Timeout)
	set(&p.SCMUpdateCacheTimeout, ch.SCMUpdateCacheTimeout)
	set(&p.CredentialID, ch.Credential)
	set(&p.DefaultEnvironmentID, ch.DefaultEnvironment)
	return p
}

func set[T any](dst, v *T) {
	if v != nil {
		*dst = *v
	}
}

// Service 存取 project 與它的 update，可以同時在多個 goroutine 中使用。寫入的方法的 actor 與稽核紀錄同
// identity.Service。鎖的順序是組織、credential、execution environment、project、工作。
type Service struct{ conn store.Conn }

// New 建立 Service。
func New(conn store.Conn) *Service { return &Service{conn: conn} }

// List 回傳符合查詢（以 Schema 組成）的一頁 project。
func (s *Service) List(ctx context.Context, q *query.Query, limit, offset int) ([]WithUpdates, error) {
	return store.List[WithUpdates](ctx, s.conn, q, columns, limit, offset)
}

// Count 回傳符合查詢的 project 數。
func (s *Service) Count(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

// ByID 回傳 ids 中存在的 project。
func (s *Service) ByID(ctx context.Context, ids []int64) (map[int64]WithUpdates, error) {
	out := map[int64]WithUpdates{}
	if len(ids) == 0 {
		return out, nil
	}
	q := query.New(Schema)
	q.And(query.SQL(func(arg func(any) string, t string) string { return t + ".id = ANY (" + arg(ids) + "::bigint[])" }))
	items, err := s.List(ctx, q, -1, 0)
	for _, p := range items {
		out[p.ID] = p
	}
	return out, err
}

// Playbooks 回傳最後一次成功的 update 找到的 playbook。
func (s *Service) Playbooks(ctx context.Context, id int64) ([]string, error) {
	files, err := db.New(s.conn).ListProjectPlaybooks(ctx, id)
	return files, notFound(err)
}

// Create 在交易 tx 中建立 p 描述的 project 並啟動第一次的 update；p 的 ID、時間與同步結果的欄位會被忽略。要先呼叫 Hold。
func (s *Service) Create(ctx context.Context, tx pgx.Tx, actor *int64, p Project) (Project, error) {
	if err := validate(p, true); err != nil {
		return Project{}, err
	}
	row, err := db.New(tx).CreateProject(ctx, db.CreateProjectParams{
		Name: p.Name, Description: p.Description, OrganizationID: p.OrganizationID,
		ScmType: p.SCMType, ScmUrl: p.SCMURL, ScmBranch: p.SCMBranch, ScmRefspec: p.SCMRefspec,
		ScmClean: p.SCMClean, ScmDeleteOnUpdate: p.SCMDeleteOnUpdate, ScmUpdateOnLaunch: p.SCMUpdateOnLaunch,
		ScmUpdateCacheTimeout: p.SCMUpdateCacheTimeout, AllowOverride: p.AllowOverride, CredentialID: p.CredentialID,
		DefaultEnvironmentID: p.DefaultEnvironmentID, Timeout: p.Timeout, ActorID: actor,
	})
	if err != nil {
		return Project{}, constraintError(err)
	}
	out := convert(row)
	if err := record(ctx, tx, actor, audit.Create, out, auditSchema.Values(out), out.OrganizationID); err != nil {
		return Project{}, err
	}
	_, err = launch(ctx, tx, actor, out, LaunchManual, nil)
	return out, err
}

// Hold 在交易 tx 中擋住 ch 指定的組織、credential 與 execution environment 被刪除，並確認 credential 的類型。不存在或
// 類型不正確時回傳欄位錯誤。
func (s *Service) Hold(ctx context.Context, tx pgx.Tx, ch Changes) error {
	q := db.New(tx)
	if ch.Organization != nil {
		if _, err := q.KeyShareOrganization(ctx, *ch.Organization); err != nil {
			return missing(err, "organization", *ch.Organization)
		}
	}
	if ch.Credential != nil && *ch.Credential != nil {
		id := **ch.Credential
		namespace, err := q.ShareCredentialNamespace(ctx, id)
		if err != nil {
			return missing(err, "credential", id)
		}
		if namespace == nil || *namespace != credential.NamespaceSCM {
			return core.FieldError("credential", "Credential kind must be 'scm'.")
		}
	}
	if ch.DefaultEnvironment != nil && *ch.DefaultEnvironment != nil {
		id := **ch.DefaultEnvironment
		if _, err := q.KeyShareExecutionEnvironment(ctx, id); err != nil {
			return missing(err, "default_environment", id)
		}
	}
	return nil
}

// Lock 在交易 tx 中依序呼叫 Hold、鎖住 project，並回傳最新的內容，給之後的 Update（以相同的 ch）、Launch 或 Delete
// 使用。不存在時回傳 core.ErrNotFound。
func (s *Service) Lock(ctx context.Context, tx pgx.Tx, id int64, ch Changes) (Project, error) {
	if err := s.Hold(ctx, tx, ch); err != nil {
		return Project{}, err
	}
	return lock(ctx, tx, id)
}

func lock(ctx context.Context, tx pgx.Tx, id int64) (Project, error) {
	row, err := db.New(tx).LockProject(ctx, id)
	return convert(row), notFound(err)
}

// RedirectsCredential 回報把 cur 改為 next 之後，是否會把原本的 credential 送到其他網址或 execution environment（安裝
// requirements.yml 時會送出 SSH 私鑰）。這時需要 credential 的使用權限，否則只能修改 project 的人可以指向自己的主機、
// repo 或映像檔，取得 credential 的內容。
func RedirectsCredential(cur, next Project) bool {
	if cur.CredentialID == nil || next.CredentialID == nil || *cur.CredentialID != *next.CredentialID {
		return false
	}
	a, b := cur.DefaultEnvironmentID, next.DefaultEnvironmentID
	sameEnvironment := a == nil && b == nil && cur.OrganizationID == next.OrganizationID || // 使用組織的預設
		a != nil && b != nil && *a == *b
	return cur.SCMURL != next.SCMURL || !sameEnvironment
}

// MovedTemplate 是隨著 project 移到其他組織的 job template。
type MovedTemplate struct {
	ID          int64
	Name        string
	InventoryID *int64
	Credentials []int64
}

// Update 對 cur 套用 ch，原始碼的來源改變時啟動 update。cur 必須是在交易 tx 中以相同的 ch 呼叫 Lock 的結果。
//
// 改變組織時，使用它的 job template 也一起移動，新組織的管理者因此可以執行它們並使用它們的 credential。allowMove 對每個這種
// job template 在移動之前檢查 actor 的權限（ADR 0053），回傳錯誤時整個交易要失敗；是 nil 時不允許移動有 job template 的 project。
func (s *Service) Update(ctx context.Context, tx pgx.Tx, actor *int64, cur Project, ch Changes, allowMove func(context.Context, MovedTemplate) error) (Project, error) {
	next := ch.Apply(cur)
	// credential 被刪除之後，仍然可以修改其他欄位。
	source := next.SCMURL != cur.SCMURL || cur.CredentialID != nil && next.CredentialID == nil
	if err := validate(next, source); err != nil {
		return Project{}, err
	}
	q := db.New(tx)
	if cur.AllowOverride && !next.AllowOverride {
		used, err := q.ListBranchOverrides(ctx, cur.ID)
		if err != nil {
			return Project{}, err
		}
		if len(used) > 0 {
			return Project{}, core.FieldError("allow_override", fmt.Sprintf(
				"One or more job templates depend on branch override behavior for this project (ids: %s).", strings.Trim(fmt.Sprint(used), "[]")))
		}
	}
	var moved []MovedTemplate
	if next.OrganizationID != cur.OrganizationID {
		// 移動之後 actor 可能因為在新組織的角色而得到權限，所以要在移動之前檢查。
		var err error
		if moved, err = lockTemplates(ctx, q, cur.ID); err != nil {
			return Project{}, err
		}
		for _, t := range moved {
			if allowMove == nil {
				return Project{}, errors.New("moving a project with job templates requires an authorization check")
			}
			if err := allowMove(ctx, t); err != nil {
				return Project{}, err
			}
		}
	}
	row, err := q.UpdateProject(ctx, db.UpdateProjectParams{
		ID: cur.ID, Name: next.Name, Description: next.Description, OrganizationID: next.OrganizationID,
		ScmType: next.SCMType, ScmUrl: next.SCMURL, ScmBranch: next.SCMBranch, ScmRefspec: next.SCMRefspec,
		ScmClean: next.SCMClean, ScmDeleteOnUpdate: next.SCMDeleteOnUpdate, ScmUpdateOnLaunch: next.SCMUpdateOnLaunch,
		ScmUpdateCacheTimeout: next.SCMUpdateCacheTimeout, AllowOverride: next.AllowOverride, CredentialID: next.CredentialID,
		DefaultEnvironmentID: next.DefaultEnvironmentID, Timeout: next.Timeout, ActorID: actor,
	})
	if err != nil {
		return Project{}, constraintError(err)
	}
	out := convert(row)
	if out.OrganizationID != cur.OrganizationID {
		if err := moveTemplates(ctx, tx, actor, moved, cur, out); err != nil {
			return Project{}, err
		}
	}
	if changes := auditSchema.Diff(cur, out); len(changes) > 0 {
		orgs := []int64{cur.OrganizationID}
		if out.OrganizationID != cur.OrganizationID {
			orgs = append(orgs, out.OrganizationID)
		}
		if err := record(ctx, tx, actor, audit.Update, out, changes, orgs...); err != nil {
			return Project{}, err
		}
	}
	if out.SCMType != cur.SCMType || out.SCMURL != cur.SCMURL || out.SCMBranch != cur.SCMBranch || out.SCMRefspec != cur.SCMRefspec {
		_, err = launch(ctx, tx, actor, out, LaunchManual, nil)
	}
	return out, err
}

// lockTemplates 鎖住使用 project 的 job template，之後它們的內容與 credential 不會改變。
func lockTemplates(ctx context.Context, q *db.Queries, projectID int64) ([]MovedTemplate, error) {
	rows, err := q.LockProjectTemplates(ctx, projectID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	creds, err := q.ListProjectTemplateCredentials(ctx, projectID) // 鎖住之後才讀取
	if err != nil {
		return nil, err
	}
	byTemplate := map[int64][]int64{}
	for _, c := range creds {
		byTemplate[c.JobTemplateID] = append(byTemplate[c.JobTemplateID], c.CredentialID)
	}
	out := make([]MovedTemplate, len(rows))
	for i, t := range rows {
		out[i] = MovedTemplate{ID: t.ID, Name: t.Name, InventoryID: t.InventoryID, Credentials: byTemplate[t.ID]}
	}
	return out, nil
}

func moveTemplates(ctx context.Context, tx pgx.Tx, actor *int64, moved []MovedTemplate, cur, next Project) error {
	if len(moved) == 0 {
		return nil
	}
	if err := db.New(tx).MoveProjectJobTemplates(ctx, db.MoveProjectJobTemplatesParams{ProjectID: next.ID, OrganizationID: next.OrganizationID}); err != nil {
		return constraintError(err)
	}
	for _, t := range moved {
		if err := audit.Record(ctx, tx, actor, audit.Entry{
			Operation: audit.Update, Object: audit.Object{Type: audit.TypeJobTemplate, ID: t.ID, Name: t.Name},
			Organizations: []int64{cur.OrganizationID, next.OrganizationID},
			Changes:       audit.Changes{"organization": [2]any{cur.OrganizationID, next.OrganizationID}},
		}); err != nil {
			return err
		}
	}
	return nil
}

// Delete 刪除 p 與它的 update、快照。p 必須是在交易 tx 中呼叫 Lock 的結果。有還沒結束的 update 或 job
// 時回傳 *core.ActiveJobsError。
func (s *Service) Delete(ctx context.Context, tx pgx.Tx, actor *int64, p Project) error {
	return remove(ctx, tx, actor, p)
}

func remove(ctx context.Context, tx pgx.Tx, actor *int64, projects ...Project) error {
	q := db.New(tx)
	ids := make([]int64, len(projects))
	for i, p := range projects {
		ids[i] = p.ID
	}
	active, err := q.ListActiveProjectJobs(ctx, ids)
	if err != nil {
		return err
	}
	if len(active) > 0 {
		e := &core.ActiveJobsError{}
		for _, j := range active {
			e.Jobs = append(e.Jobs, core.ActiveJob{ID: j.ID, Type: j.Type})
		}
		return e
	}
	if _, err := job.FailDependents(ctx, tx); err != nil { // 原因見 job.Delete
		return err
	}
	for _, p := range projects {
		if err := q.DeleteProjectUpdates(ctx, p.ID); err != nil {
			return err
		}
		if _, err := q.DeleteProject(ctx, p.ID); err != nil {
			return err
		}
		if err := record(ctx, tx, actor, audit.Delete, p, auditSchema.Values(p), p.OrganizationID); err != nil {
			return err
		}
	}
	return nil
}

// deleteOfOrganization 刪除組織下的 project 並記錄，見 identity.OnDeleteOrganization。
func deleteOfOrganization(ctx context.Context, tx pgx.Tx, actor *int64, orgID int64) error {
	rows, err := db.New(tx).LockOrganizationProjects(ctx, orgID)
	if err != nil || len(rows) == 0 {
		return err
	}
	projects := make([]Project, len(rows))
	for i, row := range rows {
		projects[i] = convert(row)
	}
	return remove(ctx, tx, actor, projects...)
}

func record(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, p Project, changes audit.Changes, orgs ...int64) error {
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeProject, ID: p.ID, Name: p.Name}, Organizations: orgs, Changes: changes,
	})
}

// validate 檢查 p 的欄位。source 為 true 時也檢查沒有 credential 時網址中的帳號。
func validate(p Project, source bool) error {
	ve := &core.ValidationError{}
	for _, f := range []struct {
		name, value string
		limit       int
	}{
		{"name", p.Name, maxName},
		{"description", p.Description, 0},
		{"scm_url", p.SCMURL, MaxURL},
		{"scm_branch", p.SCMBranch, MaxBranch},
		{"scm_refspec", p.SCMRefspec, MaxRefspec},
	} {
		switch {
		case strings.ContainsRune(f.value, 0):
			ve.AddField(f.name, "Null characters are not allowed.")
		case f.name == "name" && f.value == "":
			ve.AddField(f.name, "This field may not be blank.")
		case f.limit > 0 && utf8.RuneCountInString(f.value) > f.limit:
			ve.AddField(f.name, fmt.Sprintf("Ensure this field has no more than %d characters.", f.limit))
		case f.name == "scm_url":
			if msg := checkSettingsURL(f.value); msg != "" {
				ve.AddField(f.name, msg)
			} else if source && p.CredentialID == nil && hasUsername(f.value) {
				ve.AddField(f.name, "The SCM URL must not contain a username without a credential, because it could be an access token. Use a Source Control credential instead.")
			}
		}
	}
	if p.SCMType != TypeGit {
		ve.AddField("scm_type", "Only git projects are supported.")
	}
	for _, f := range []struct {
		name  string
		value int32
	}{{"timeout", p.Timeout}, {"scm_update_cache_timeout", p.SCMUpdateCacheTimeout}} {
		if f.value < 0 {
			ve.AddField(f.name, "Ensure this value is greater than or equal to 0.")
		}
	}
	return ve.Err()
}

// checkSettingsURL 檢查要存進資料庫的網址，回傳錯誤訊息。網址沒有加密，所以不可以含有密碼。
func checkSettingsURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "SCM URL is required."
	}
	r, err := parseRemote(raw)
	switch {
	case err != nil:
		return "Invalid SCM URL: " + err.Error() + "."
	case r.password != "":
		return "The SCM URL must not contain a password. Use a Source Control credential instead."
	}
	return ""
}

// hasUsername 回報 raw 是否含有帳號。有些服務接受以 token 作為帳號，而網址沒有加密；ssh 的帳號（例如 git）不是機密。
func hasUsername(raw string) bool {
	r, err := parseRemote(raw)
	return err == nil && r.scheme != "ssh" && r.user != ""
}

// MaxInt 是 timeout 等欄位的上限。
const MaxInt = math.MaxInt32

func convert(r db.Project) Project {
	return Project{
		ID: r.ID, Name: r.Name, Description: r.Description, OrganizationID: r.OrganizationID,
		Settings: Settings{
			SCMType: r.ScmType, SCMURL: r.ScmUrl, SCMBranch: r.ScmBranch, SCMRefspec: r.ScmRefspec, SCMClean: r.ScmClean,
			SCMDeleteOnUpdate: r.ScmDeleteOnUpdate, CredentialID: r.CredentialID, Timeout: r.Timeout,
		},
		SCMUpdateOnLaunch: r.ScmUpdateOnLaunch, SCMUpdateCacheTimeout: r.ScmUpdateCacheTimeout, AllowOverride: r.AllowOverride,
		DefaultEnvironmentID: r.DefaultEnvironmentID, SCMRevision: r.ScmRevision, Requirements: r.Requirements,
		Created: r.Created, Modified: r.Modified, CreatedByID: r.CreatedByID, ModifiedByID: r.ModifiedByID,
	}
}

func constraintError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch {
		case pgErr.ConstraintName == "projects_organization_id_name_key":
			return core.NonFieldError("Project with this Name and Organization already exists.")
		case pgErr.ConstraintName == "job_templates_organization_id_name_key": // 移動 project 的 job template
			return core.FieldError("organization", "A job template of this project has the same name as one in the new organization.")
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
