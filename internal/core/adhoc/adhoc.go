package adhoc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// job_type 的值與 launch_type，同 AWX。
const (
	TypeRun      = "run"
	TypeCheck    = "check"
	LaunchManual = "manual"
)

// DefaultModule 是沒有指定時的 module。
const DefaultModule = "command"

// maxName 是名稱的長度上限，超過時截斷，同 AWX。
const maxName = 512

// Options 是要執行的內容。
type Options struct {
	JobType       string `db:"job_type"`
	InventoryID   *int64 `db:"inventory_id"`
	CredentialID  *int64 `db:"credential_id"`
	EnvironmentID *int64 `db:"requested_environment_id"`
	Limit         string `db:"host_limit"`
	ModuleName    string `db:"module_name"`
	ModuleArgs    string `db:"module_args"`
	Forks         int32  `db:"forks"`
	Verbosity     int32  `db:"verbosity"`
	ExtraVars     string `db:"extra_vars"`
	BecomeEnabled bool   `db:"become_enabled"`
	DiffMode      bool   `db:"diff_mode"`
}

// Command 是一次執行。
type Command struct {
	job.Job
	Options
	// HasCredential 為 true 而 CredentialID 是 nil 時，表示 credential 已被刪除。
	HasCredential bool
}

// Service 存取 ad hoc command，可以同時在多個 goroutine 中使用。寫入的方法的 actor 與稽核紀錄同 identity.Service。
type Service struct {
	conn     store.Conn
	keys     *secret.Keyring
	creds    *credential.Service
	settings *settings.Store
}

// New 建立 Service。
func New(conn store.Conn, keys *secret.Keyring, st *settings.Store) *Service {
	return &Service{conn: conn, keys: keys, creds: credential.New(conn, keys), settings: st}
}

// Schema 是 ad hoc command 可以篩選、排序與搜尋的欄位。{t} 是 ad_hoc_commands，{t}j 是 unified_jobs。
var Schema = &query.Schema{
	Model: "AdHocCommand", Type: "ad_hoc_command", Table: "ad_hoc_commands {t} JOIN unified_jobs {t}j ON {t}j.id = {t}.id",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}j.name", Type: query.String},
		{Name: "launch_type", Column: "{t}j.launch_type", Type: query.String},
		{Name: "status", Column: "{t}j.status", Type: query.String},
		{Name: "failed", Column: "{t}j.failed", Type: query.Bool},
		{Name: "started", Column: "{t}j.started", Type: query.Time},
		{Name: "finished", Column: "{t}j.finished", Type: query.Time},
		{Name: "canceled_on", Column: "{t}j.canceled_on", Type: query.Time},
		{Name: "job_explanation", Column: "{t}j.job_explanation", Type: query.String},
		{Name: "execution_node", Column: "{t}j.execution_node", Type: query.String},
		{Name: "execution_environment", Column: "coalesce({t}j.execution_environment_id, {t}.requested_environment_id)", Type: query.Int},
		{Name: "work_unit_id", Column: "{t}j.work_unit_id", Type: query.String},
		{Name: "job_type", Column: "{t}.job_type", Type: query.String},
		inventory.Ref("inventory", "inventory_id"),
		{Name: "limit", Column: "{t}.host_limit", Type: query.String},
		{Name: "credential", Column: "{t}.credential_id", Type: query.Int},
		{Name: "module_name", Column: "{t}.module_name", Type: query.String},
		{Name: "module_args", Column: "{t}.module_args", Type: query.String},
		{Name: "forks", Column: "{t}.forks", Type: query.Int},
		{Name: "verbosity", Column: "{t}.verbosity", Type: query.Int},
		{Name: "extra_vars", Column: "{t}.extra_vars", Type: query.String},
		{Name: "become_enabled", Column: "{t}.become_enabled", Type: query.Bool},
		{Name: "diff_mode", Column: "{t}.diff_mode", Type: query.Bool},
		{Name: "created", Column: "{t}j.created", Type: query.Time},
		{Name: "modified", Column: "{t}j.modified", Type: query.Time},
		createdBy(),
	},
	Search: []string{"name"},
	Order:  []string{"id"},
}

// createdBy 是 unified_jobs 的 created_by。
func createdBy() query.Field {
	f := identity.UserRef("created_by", "created_by_id")
	rel := *f.Relation
	f.Column, rel.Where = "{t}j.created_by_id", "{r}.id = {t}j.created_by_id"
	f.Relation = &rel
	return f
}

// List 回傳符合查詢（以 Schema 組成）的一頁 ad hoc command。
func (s *Service) List(ctx context.Context, q *query.Query, limit, offset int) ([]Command, error) {
	return list(ctx, s.conn, q, limit, offset)
}

// Count 回傳符合查詢的 ad hoc command 數。
func (s *Service) Count(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

func list(ctx context.Context, conn store.Conn, q *query.Query, limit, offset int) ([]Command, error) {
	type item struct {
		ID            int64 `db:"id"`
		HasCredential bool  `db:"has_credential"`
		Options
	}
	rows, err := store.List[item](ctx, conn, q, "{t}.id, {t}.has_credential, {t}.job_type, {t}.inventory_id, {t}.credential_id, "+
		"{t}.requested_environment_id, {t}.host_limit, {t}.module_name, {t}.module_args, {t}.forks, {t}.verbosity, {t}.extra_vars, "+
		"{t}.become_enabled, {t}.diff_mode", limit, offset)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	jobs, err := job.ByID(ctx, conn, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Command, 0, len(rows))
	for _, r := range rows {
		if j, ok := jobs[r.ID]; ok { // 查詢期間可能被刪除
			out = append(out, Command{Job: j, Options: r.Options, HasCredential: r.HasCredential})
		}
	}
	return out, nil
}

// Get 回傳 ad hoc command，不存在時是 core.ErrNotFound。
func (s *Service) Get(ctx context.Context, id int64) (Command, error) { return get(ctx, s.conn, id) }

func get(ctx context.Context, conn store.Conn, id int64) (Command, error) {
	q := query.New(Schema)
	q.And(Schema.Eq("id", id))
	items, err := list(ctx, conn, q, 1, 0)
	if err == nil && len(items) == 0 {
		err = core.ErrNotFound
	}
	if err != nil {
		return Command{}, err
	}
	return items[0], nil
}

// Check 檢查 o 本身的欄位，不合格時回傳 *core.ValidationError。要讀取設定，所以在交易之外呼叫。
func (s *Service) Check(ctx context.Context, o Options) error {
	ve := &core.ValidationError{}
	if o.InventoryID == nil {
		ve.AddField("inventory", "This field may not be null.")
	}
	if o.JobType != TypeRun && o.JobType != TypeCheck {
		ve.AddField("job_type", fmt.Sprintf(`"%s" is not a valid choice.`, o.JobType))
	}
	for name, v := range map[string]string{"limit": o.Limit, "module_name": o.ModuleName, "module_args": o.ModuleArgs, "extra_vars": o.ExtraVars} {
		if strings.ContainsRune(v, 0) {
			ve.AddField(name, "Null characters are not allowed.")
		}
	}
	if inventory.PatternReadsFile(o.Limit) {
		ve.AddField("limit", "Reading host patterns from a file (@) is not allowed.")
	}
	if err := s.CheckModule(ctx, o); err != nil {
		e, ok := errors.AsType[*ModuleError](err)
		if !ok {
			return err
		}
		ve.AddField(e.Field, e.Message)
	}
	if o.ModuleArgs == "" && (o.ModuleName == "command" || o.ModuleName == "shell") {
		ve.AddField("module_args", fmt.Sprintf("No argument passed to %s module.", o.ModuleName))
	}
	if o.Verbosity < 0 || o.Verbosity > 5 {
		ve.AddField("verbosity", fmt.Sprintf(`"%d" is not a valid choice.`, o.Verbosity))
	}
	limit, err := s.settings.Int(ctx, settings.MaxForks)
	if err != nil {
		return err
	}
	switch {
	case o.Forks < 0:
		ve.AddField("forks", "Ensure this value is greater than or equal to 0.")
	case limit > 0 && int64(o.Forks) > limit:
		ve.AddField("forks", fmt.Sprintf("Maximum number of forks (%d) exceeded.", limit))
	}
	if vars, err := inventory.ParseVariables(o.ExtraVars); err != nil {
		ve.AddField("extra_vars", err.Error())
	} else if names := connectionVars(vars); len(names) > 0 {
		ve.AddField("extra_vars", strings.Join(names, ", ")+" are prohibited from use in ad hoc commands.")
	}
	return ve.Err()
}

// connectionVars 回傳 vars 中可以改變連線的對象與方式的變數，它們會把 credential 送到其他地方：ansible_ 開頭的，以及
// inventory_hostname（沒有 ansible_host 時是連線的位址，extra vars 可以蓋過它）。
func connectionVars(vars map[string]any) []string {
	var out []string
	for name := range vars {
		if strings.HasPrefix(name, "ansible_") || name == "inventory_hostname" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// ModuleError 表示設定不允許使用這個 module 或參數，訊息同 AWX。
type ModuleError struct{ Field, Message string }

func (e *ModuleError) Error() string { return e.Message }

// CheckModule 依目前的設定檢查 module 與參數，不允許時回傳 *ModuleError。開始執行時再檢查一次：等待期間設定可能改變。
func (s *Service) CheckModule(ctx context.Context, o Options) error {
	modules, err := s.settings.StringList(ctx, settings.AdHocCommands)
	if err != nil {
		return err
	}
	if !slices.Contains(modules, o.ModuleName) {
		return &ModuleError{"module_name", "Unsupported module for ad hoc commands."}
	}
	mode, err := s.settings.String(ctx, settings.AllowJinjaInExtraVars)
	if err != nil {
		return err
	}
	if mode != settings.JinjaAlways && hasTemplate(o.ModuleArgs) {
		return &ModuleError{"module_args", "Inline Jinja variables are not allowed."}
	}
	return nil
}

// Hold 在交易 tx 中擋住 o 使用的物件被刪除，在 Run 之前呼叫。不存在時回傳欄位錯誤。
func (s *Service) Hold(ctx context.Context, tx pgx.Tx, o Options) error {
	if err := s.keys.Hold(ctx, tx); err != nil {
		return err
	}
	q := db.New(tx)
	if o.InventoryID != nil { // 建立工作時的外鍵也會鎖住組織，與刪除組織的順序相反會 deadlock，所以先鎖
		org, err := q.GetInventoryOrganization(ctx, *o.InventoryID)
		if err == nil {
			_, err = q.KeyShareOrganization(ctx, org)
		}
		if err != nil {
			return missing(err, "inventory", *o.InventoryID) // 組織剛被刪除時，inventory 也不存在
		}
	}
	if o.CredentialID != nil {
		found, err := q.KeyShareCredentials(ctx, []int64{*o.CredentialID})
		if err == nil && len(found) == 0 {
			err = pgx.ErrNoRows
		}
		if err != nil {
			return missing(err, "credential", *o.CredentialID)
		}
	}
	if o.EnvironmentID != nil {
		if _, err := q.KeyShareExecutionEnvironment(ctx, *o.EnvironmentID); err != nil {
			return missing(err, "execution_environment", *o.EnvironmentID)
		}
	}
	if o.InventoryID != nil {
		if _, err := q.KeyShareInventory(ctx, *o.InventoryID); err != nil {
			return missing(err, "inventory", *o.InventoryID)
		}
	}
	return nil
}

// Run 建立並啟動 ad hoc command。o 已經通過 Check，並在交易 tx 中以 Hold 鎖住。passwords 是啟動時輸入的密碼（名稱 → 值）。
// credential 不合適或缺少密碼時回傳 *core.ValidationError，組織的 host 數超過 max_hosts 時回傳 *inventory.HostLimitError。
func (s *Service) Run(ctx context.Context, tx pgx.Tx, actor *int64, o Options, passwords map[string]string) (Command, error) {
	used, err := s.passwords(ctx, tx, o.CredentialID, passwords)
	if err != nil {
		return Command{}, err
	}
	if err := inventory.CheckHostLimit(ctx, tx, *o.InventoryID); err != nil {
		return Command{}, err
	}
	q := db.New(tx)
	orgID, err := q.GetInventoryOrganization(ctx, *o.InventoryID)
	if err != nil {
		return Command{}, err
	}
	j, err := job.Create(ctx, tx, actor, job.Params{Type: job.TypeAdHocCommand, Name: name(o), LaunchType: LaunchManual, OrganizationID: &orgID})
	if err != nil {
		return Command{}, err
	}
	if err := q.CreateAdHocCommand(ctx, db.CreateAdHocCommandParams{
		ID: j.ID, JobType: o.JobType, InventoryID: o.InventoryID, CredentialID: o.CredentialID, HasCredential: o.CredentialID != nil,
		RequestedEnvironmentID: o.EnvironmentID, HostLimit: o.Limit, ModuleName: o.ModuleName, ModuleArgs: o.ModuleArgs, Forks: o.Forks,
		Verbosity: o.Verbosity, ExtraVars: o.ExtraVars, BecomeEnabled: o.BecomeEnabled, DiffMode: o.DiffMode,
	}); err != nil {
		return Command{}, err
	}
	if err := job.SavePasswords(ctx, tx, s.keys, j.ID, used); err != nil {
		return Command{}, err
	}
	if err := job.Start(ctx, tx, j.ID); err != nil {
		return Command{}, err
	}
	out, err := get(ctx, tx, j.ID)
	if err != nil {
		return Command{}, err
	}
	return out, record(ctx, tx, actor, audit.Create, out, values(out))
}

// name 是 module 與參數，同 AWX。
func name(o Options) string {
	n := o.ModuleName
	if o.ModuleArgs != "" {
		n += ": " + o.ModuleArgs
	}
	if utf8.RuneCountInString(n) > maxName {
		n = string([]rune(n)[:maxName-1]) + "…"
	}
	return n
}

// passwords 檢查 credential 的類型，並從 given 取出它需要的密碼。
func (s *Service) passwords(ctx context.Context, tx pgx.Tx, id *int64, given map[string]string) (map[string]string, error) {
	if id == nil {
		return map[string]string{}, nil
	}
	c, t, err := s.credential(ctx, s.creds.WithTx(tx), *id)
	if err != nil {
		return nil, err
	}
	if t.NamespaceName() != credential.NamespaceMachine {
		return nil, core.FieldError("credential", "You must provide a machine / SSH credential.")
	}
	names, err := c.Prompts(t)
	if err != nil {
		return nil, err
	}
	ve, used := &core.ValidationError{}, map[string]string{}
	for name := range names {
		if given[name] == "" {
			ve.AddField("passwords_needed_to_start", name)
			continue
		}
		used[name] = given[name]
	}
	slices.Sort(ve.Fields["passwords_needed_to_start"])
	return used, ve.Err()
}

func (s *Service) credential(ctx context.Context, svc *credential.Service, id int64) (credential.Credential, credential.Type, error) {
	q := query.New(credential.Schema)
	q.And(credential.Schema.Eq("id", id))
	found, err := svc.List(ctx, q, 1, 0)
	if err == nil && len(found) == 0 {
		err = core.ErrNotFound
	}
	if err != nil {
		return credential.Credential{}, credential.Type{}, err
	}
	t, err := svc.GetType(ctx, found[0].CredentialTypeID)
	return found[0], t, err
}

// CredentialPrompts 回傳還沒結束的 c 啟動時輸入的密碼（credential 的欄位 → 值），給 credential.Service.Resolve 使用。
// 含有明文，不可記錄。
func (s *Service) CredentialPrompts(ctx context.Context, c Command) (map[string]string, error) {
	passwords, err := job.Passwords(ctx, s.conn, s.keys, c.ID)
	if err != nil || len(passwords) == 0 || c.CredentialID == nil {
		return nil, err
	}
	cred, t, err := s.credential(ctx, s.creds, *c.CredentialID)
	if err != nil {
		return nil, err
	}
	return cred.PromptValues(t, passwords)
}

// Relaunch 回傳重新執行 c 的內容，給 Check、Hold 與 Run 使用。使用的 inventory 或 credential 已經刪除時回傳欄位錯誤。
func Relaunch(c Command) (Options, error) {
	switch {
	case c.InventoryID == nil:
		return Options{}, core.FieldError("inventory", "The inventory used by this command has been deleted.")
	case c.HasCredential && c.CredentialID == nil:
		return Options{}, core.FieldError("credential", "The credential used by this command has been deleted.")
	}
	return c.Options, nil
}

// Lock 在交易 tx 中鎖住 ad hoc command，給之後的 Cancel 或 Delete 使用。不存在時回傳 core.ErrNotFound。
func (s *Service) Lock(ctx context.Context, tx pgx.Tx, id int64) (Command, error) {
	if _, err := job.Lock(ctx, tx, id); err != nil {
		return Command{}, err
	}
	return get(ctx, tx, id)
}

// Cancel 要求取消 c 並記錄，行為同 job.Cancel。
func (s *Service) Cancel(ctx context.Context, tx pgx.Tx, actor *int64, c Command) error {
	next, err := job.Cancel(ctx, tx, c.ID)
	if err != nil || c.CancelFlag {
		return err
	}
	after := c
	after.Job = next
	return record(ctx, tx, actor, audit.Update, c, auditSchema.Diff(c, after))
}

// Delete 刪除 c 的紀錄，還沒結束時回傳 *core.ActiveJobsError。
func (s *Service) Delete(ctx context.Context, tx pgx.Tx, actor *int64, c Command) error {
	if err := job.Delete(ctx, tx, c.Job); err != nil {
		return err
	}
	return record(ctx, tx, actor, audit.Delete, c, values(c))
}

// module_args 記錄內容，才查得到執行了什麼；extra_vars 常被用來傳遞密碼，只記錄有提供（ADR 0055）。
var auditSchema = audit.Define(audit.TypeAdHocCommand, []audit.Field[Command]{
	{Name: "job_type", Get: func(c Command) any { return c.JobType }},
	{Name: "inventory", Get: func(c Command) any { return c.InventoryID }},
	{Name: "limit", Get: func(c Command) any { return c.Limit }},
	{Name: "credential", Get: func(c Command) any { return c.CredentialID }},
	{Name: "execution_environment", Get: func(c Command) any { return c.EnvironmentID }},
	{Name: "module_name", Get: func(c Command) any { return c.ModuleName }},
	{Name: "module_args", Get: func(c Command) any { return c.ModuleArgs }},
	{Name: "forks", Get: func(c Command) any { return c.Forks }},
	{Name: "verbosity", Get: func(c Command) any { return c.Verbosity }},
	{Name: "become_enabled", Get: func(c Command) any { return c.BecomeEnabled }},
	{Name: "diff_mode", Get: func(c Command) any { return c.DiffMode }},
	{Name: "cancel_flag", Get: func(c Command) any { return c.CancelFlag }},
}, "extra_vars")

func values(c Command) audit.Changes {
	if c.ExtraVars != "" {
		return auditSchema.Values(c, "extra_vars")
	}
	return auditSchema.Values(c)
}

// record 的物件名稱是 module，完整的參數在 changes 中。
func record(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, c Command, changes audit.Changes) error {
	e := audit.Entry{Operation: op, Object: audit.Object{Type: audit.TypeAdHocCommand, ID: c.ID, Name: c.ModuleName}, Changes: changes}
	if c.OrganizationID != nil {
		e.Organizations = []int64{*c.OrganizationID}
	}
	if c.InventoryID != nil {
		e.Inventory = *c.InventoryID
		n, err := db.New(tx).GetInventoryName(ctx, *c.InventoryID)
		if err != nil {
			return err
		}
		e.Related = &audit.Object{Type: audit.TypeInventory, ID: *c.InventoryID, Name: n}
	}
	return audit.Record(ctx, tx, actor, e)
}

// missing 把使用的物件不存在轉成欄位錯誤。
func missing(err error, field string, id int64) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return core.FieldError(field, fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id))
	}
	return err
}
