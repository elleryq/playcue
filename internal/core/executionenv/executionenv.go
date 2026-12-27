package executionenv

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	maxName  = 512
	maxImage = 1024
)

// 拉取映像檔的時機。空字串使用 podman 的預設（沒有映像檔時才拉取）。
const (
	PullAlways  = "always"
	PullMissing = "missing"
	PullNever   = "never"
)

// ExecutionEnvironment 是一個 execution environment。
type ExecutionEnvironment struct {
	ID          int64  `db:"id"`
	Name        string `db:"name"`
	Description string `db:"description"`
	// OrganizationID 是 nil 時是全域的：所有人都看得到，只有 superuser 能修改。
	OrganizationID *int64 `db:"organization_id"`
	Image          string `db:"image"`
	// CredentialID 是拉取映像檔使用的 Container Registry credential。
	CredentialID *int64    `db:"credential_id"`
	Pull         string    `db:"pull"`
	Created      time.Time `db:"created"`
	Modified     time.Time `db:"modified"`
	CreatedByID  *int64    `db:"created_by_id"`
	ModifiedByID *int64    `db:"modified_by_id"`
}

const columns = "{t}.id, {t}.name, {t}.description, {t}.organization_id, {t}.image, {t}.credential_id, {t}.pull, " +
	"{t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id"

var auditSchema = audit.Define(audit.TypeExecutionEnvironment, []audit.Field[ExecutionEnvironment]{
	{Name: "name", Get: func(e ExecutionEnvironment) any { return e.Name }},
	{Name: "description", Get: func(e ExecutionEnvironment) any { return e.Description }},
	{Name: "organization", Get: func(e ExecutionEnvironment) any { return e.OrganizationID }},
	{Name: "image", Get: func(e ExecutionEnvironment) any { return e.Image }},
	{Name: "credential", Get: func(e ExecutionEnvironment) any { return e.CredentialID }},
	{Name: "pull", Get: func(e ExecutionEnvironment) any { return e.Pull }},
})

func init() { identity.OnDeleteOrganization(deleteOfOrganization) }

// Changes 是要修改的欄位，nil 表示不修改；Organization 與 Credential 指向 nil 時清除。
type Changes struct {
	Name, Description, Image, Pull *string
	Organization, Credential       **int64
}

// Apply 回傳套用變更後的 e。
func (ch Changes) Apply(e ExecutionEnvironment) ExecutionEnvironment {
	set(&e.Name, ch.Name)
	set(&e.Description, ch.Description)
	set(&e.Image, ch.Image)
	set(&e.Pull, ch.Pull)
	set(&e.OrganizationID, ch.Organization)
	set(&e.CredentialID, ch.Credential)
	return e
}

func set[T any](dst, v *T) {
	if v != nil {
		*dst = *v
	}
}

// Service 存取 execution environment，可以同時在多個 goroutine 中使用。寫入的方法的 actor 與稽核紀錄同
// identity.Service。
type Service struct {
	conn     store.Conn
	creds    *credential.Service
	settings *settings.Store
}

// New 建立 Service。
func New(conn store.Conn, creds *credential.Service, st *settings.Store) *Service {
	return &Service{conn: conn, creds: creds, settings: st}
}

// List 回傳符合查詢（以 Schema 組成）的一頁 execution environment。
func (s *Service) List(ctx context.Context, q *query.Query, limit, offset int) ([]ExecutionEnvironment, error) {
	return store.List[ExecutionEnvironment](ctx, s.conn, q, columns, limit, offset)
}

// Count 回傳符合查詢的 execution environment 數。
func (s *Service) Count(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

// ByID 回傳 ids 中存在的 execution environment。
func (s *Service) ByID(ctx context.Context, ids []int64) (map[int64]ExecutionEnvironment, error) {
	out := map[int64]ExecutionEnvironment{}
	if len(ids) == 0 {
		return out, nil
	}
	q := query.New(Schema)
	q.And(query.SQL(func(arg func(any) string, t string) string { return t + ".id = ANY (" + arg(ids) + "::bigint[])" }))
	items, err := s.List(ctx, q, -1, 0)
	for _, e := range items {
		out[e.ID] = e
	}
	return out, err
}

// Create 在交易 tx 中建立 e 描述的 execution environment；e 的 ID 與時間欄位會被忽略。要先呼叫 Hold。
func (s *Service) Create(ctx context.Context, tx pgx.Tx, actor *int64, e ExecutionEnvironment) (ExecutionEnvironment, error) {
	if err := validate(e); err != nil {
		return ExecutionEnvironment{}, err
	}
	row, err := db.New(tx).CreateExecutionEnvironment(ctx, db.CreateExecutionEnvironmentParams{
		Name: e.Name, Description: e.Description, OrganizationID: e.OrganizationID, Image: e.Image,
		CredentialID: e.CredentialID, Pull: e.Pull, ActorID: actor,
	})
	if err != nil {
		return ExecutionEnvironment{}, constraintError(err)
	}
	out := ExecutionEnvironment(row)
	return out, record(ctx, tx, actor, audit.Create, out, auditSchema.Values(out), out.OrganizationID)
}

// Hold 在交易 tx 中擋住 ch 指定的組織與 credential 被刪除，並確認 credential 的類型。不存在或類型不正確時回傳欄位
// 錯誤。鎖的順序是組織、credential、execution environment，與刪除組織相同。
func (s *Service) Hold(ctx context.Context, tx pgx.Tx, ch Changes) error {
	q := db.New(tx)
	if ch.Organization != nil && *ch.Organization != nil {
		id := **ch.Organization
		if _, err := q.KeyShareOrganization(ctx, id); errors.Is(err, pgx.ErrNoRows) {
			return invalidPK("organization", id)
		} else if err != nil {
			return err
		}
	}
	if ch.Credential != nil && *ch.Credential != nil {
		id := **ch.Credential
		namespace, err := q.ShareCredentialNamespace(ctx, id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return invalidPK("credential", id)
		case err != nil:
			return err
		case namespace == nil || *namespace != credential.NamespaceRegistry:
			return core.FieldError("credential", "Only Container Registry credentials can be associated with an Execution Environment")
		}
	}
	return nil
}

// Lock 在交易 tx 中依序呼叫 Hold、鎖住 execution environment，並回傳最新的內容，給之後的 Update（以相同的 ch）
// 使用。不存在時回傳 core.ErrNotFound。
func (s *Service) Lock(ctx context.Context, tx pgx.Tx, id int64, ch Changes) (ExecutionEnvironment, error) {
	if err := s.Hold(ctx, tx, ch); err != nil {
		return ExecutionEnvironment{}, err
	}
	return lock(ctx, tx, id)
}

// LockForDelete 同 Lock，給之後的 Delete 使用：先鎖住以它為預設的組織，刪除時會清除它們的欄位。
func (s *Service) LockForDelete(ctx context.Context, tx pgx.Tx, id int64) (ExecutionEnvironment, error) {
	if _, err := db.New(tx).LockOrganizationsUsingEnvironment(ctx, &id); err != nil {
		return ExecutionEnvironment{}, err
	}
	return lock(ctx, tx, id)
}

func lock(ctx context.Context, tx pgx.Tx, id int64) (ExecutionEnvironment, error) {
	row, err := db.New(tx).LockExecutionEnvironment(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = core.ErrNotFound
	}
	return ExecutionEnvironment(row), err
}

// Update 對 cur 套用 ch。cur 必須是在交易 tx 中以相同的 ch 呼叫 Lock 的結果。組織只能清除，不能換成其他組織
// （同 AWX）；清除時刪除它的角色指派，全域的不能有指派。
func (s *Service) Update(ctx context.Context, tx pgx.Tx, actor *int64, cur ExecutionEnvironment, ch Changes) (ExecutionEnvironment, error) {
	next := ch.Apply(cur)
	if err := CheckOrganization(cur, ch); err != nil {
		return ExecutionEnvironment{}, err
	}
	if err := validate(next); err != nil {
		return ExecutionEnvironment{}, err
	}
	if cur.OrganizationID != nil && next.OrganizationID == nil {
		if err := rbac.RemoveObjectAssignments(ctx, tx, actor, rbac.Object{Type: rbac.TypeExecutionEnvironment, ID: cur.ID}); err != nil {
			return ExecutionEnvironment{}, err
		}
	}
	row, err := db.New(tx).UpdateExecutionEnvironment(ctx, db.UpdateExecutionEnvironmentParams{
		ID: cur.ID, Name: next.Name, Description: next.Description, OrganizationID: next.OrganizationID, Image: next.Image,
		CredentialID: next.CredentialID, Pull: next.Pull, ActorID: actor,
	})
	if err != nil {
		return ExecutionEnvironment{}, constraintError(err)
	}
	out := ExecutionEnvironment(row)
	changes := auditSchema.Diff(cur, out)
	if len(changes) == 0 {
		return out, nil
	}
	return out, record(ctx, tx, actor, audit.Update, out, changes, cur.OrganizationID)
}

// CheckOrganization 檢查 ch 沒有把 cur 換到其他組織。
func CheckOrganization(cur ExecutionEnvironment, ch Changes) error {
	if ch.Organization == nil || *ch.Organization == nil || cur.OrganizationID != nil && **ch.Organization == *cur.OrganizationID {
		return nil
	}
	return core.FieldError("organization", "Cannot change the organization of an execution environment")
}

// Delete 刪除 e。e 必須是在交易 tx 中呼叫 LockForDelete 的結果。以它為預設的組織改為沒有預設。
func (s *Service) Delete(ctx context.Context, tx pgx.Tx, actor *int64, e ExecutionEnvironment) error {
	return remove(ctx, tx, actor, e)
}

func remove(ctx context.Context, tx pgx.Tx, actor *int64, e ExecutionEnvironment) error {
	if _, err := db.New(tx).DeleteExecutionEnvironment(ctx, e.ID); err != nil {
		return err
	}
	return record(ctx, tx, actor, audit.Delete, e, auditSchema.Values(e), e.OrganizationID)
}

// deleteOfOrganization 刪除組織下的 execution environment 並記錄，見 identity.OnDeleteOrganization。
func deleteOfOrganization(ctx context.Context, tx pgx.Tx, actor *int64, orgID int64) error {
	rows, err := db.New(tx).LockOrganizationExecutionEnvironments(ctx, &orgID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := remove(ctx, tx, actor, ExecutionEnvironment(row)); err != nil {
			return err
		}
	}
	return nil
}

func record(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, e ExecutionEnvironment, changes audit.Changes, org *int64) error {
	entry := audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeExecutionEnvironment, ID: e.ID, Name: e.Name}, Changes: changes,
	}
	if org != nil {
		entry.Organizations = []int64{*org}
	}
	return audit.Record(ctx, tx, actor, entry)
}

// imagePattern 是容器映像檔的完整名稱：[<registry>[:<port>]/]<路徑>[:<tag>][@<digest>]，文法見
// https://github.com/distribution/reference/blob/v0.6.0/reference.go
var imagePattern = func() *regexp.Regexp {
	const (
		domainPart = `[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?`
		pathPart   = `[a-z0-9]+(?:(?:[_.]|__|-*)[a-z0-9]+)*`
		tag        = `[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}`
		digest     = `[A-Za-z][A-Za-z0-9]*(?:[-_+.][A-Za-z][A-Za-z0-9]*)*:[0-9a-fA-F]{32,}`
	)
	return regexp.MustCompile(`^(?:` + domainPart + `(?:\.` + domainPart + `)*(?::[0-9]+)?/)?` +
		pathPart + `(?:/` + pathPart + `)*(?::` + tag + `)?(?:@` + digest + `)?$`)
}()

func validate(e ExecutionEnvironment) error {
	ve := &core.ValidationError{}
	for _, f := range []struct {
		name, value string
		required    bool
		limit       int
	}{
		{"name", e.Name, true, maxName}, {"description", e.Description, false, 0}, {"image", e.Image, true, maxImage},
	} {
		switch {
		case strings.ContainsRune(f.value, 0):
			ve.AddField(f.name, "Null characters are not allowed.")
		case f.required && f.value == "":
			ve.AddField(f.name, "This field may not be blank.")
		case f.limit > 0 && utf8.RuneCountInString(f.value) > f.limit:
			ve.AddField(f.name, fmt.Sprintf("Ensure this field has no more than %d characters.", f.limit))
		case f.name == "image" && !imagePattern.MatchString(f.value):
			ve.AddField(f.name, fmt.Sprintf("The container image name %s is not valid", f.value))
		}
	}
	if !slices.Contains([]string{"", PullAlways, PullMissing, PullNever}, e.Pull) {
		ve.AddField("pull", fmt.Sprintf("%q is not a valid choice.", e.Pull))
	}
	return ve.Err()
}

func constraintError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch {
		case pgErr.ConstraintName == "execution_environments_name_key":
			return core.FieldError("name", "Execution environment with this Name already exists.")
		case pgErr.Code == "23503" && core.IsActorConstraint(pgErr.ConstraintName):
			return fmt.Errorf("%w (%s)", core.ErrUnknownActor, pgErr.ConstraintName)
		}
	}
	return err
}

func invalidPK(field string, id int64) error {
	return core.FieldError(field, fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id))
}
