package inventory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const maxName = 512

// Inventory 是一個 inventory。
type Inventory struct {
	ID             int64  `db:"id"`
	Name           string `db:"name"`
	Description    string `db:"description"`
	OrganizationID int64  `db:"organization_id"`
	// Variables 是使用者輸入的 YAML 或 JSON 原文，以 ParseVariables 解析。
	Variables string `db:"variables"`
	// PreventInstanceGroupFallback 只保留給 API 相容，目前沒有 instance group。
	PreventInstanceGroupFallback bool      `db:"prevent_instance_group_fallback"`
	Created                      time.Time `db:"created"`
	Modified                     time.Time `db:"modified"`
	CreatedByID                  *int64    `db:"created_by_id"`
	ModifiedByID                 *int64    `db:"modified_by_id"`
}

// Counted 是 inventory 與它的 host、group 數。
type Counted struct {
	Inventory
	TotalHosts  int64 `db:"total_hosts"`
	TotalGroups int64 `db:"total_groups"`
}

const (
	inventoryColumns = "{t}.id, {t}.name, {t}.description, {t}.organization_id, {t}.variables, {t}.prevent_instance_group_fallback, " +
		"{t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id, " +
		totalHosts + " AS total_hosts, " + totalGroups + " AS total_groups"
)

var inventoryAudit = audit.Define(audit.TypeInventory, []audit.Field[Inventory]{
	{Name: "name", Get: func(i Inventory) any { return i.Name }},
	{Name: "description", Get: func(i Inventory) any { return i.Description }},
	{Name: "organization", Get: func(i Inventory) any { return i.OrganizationID }},
	{Name: "variables", Get: func(i Inventory) any { return i.Variables }},
	{Name: "prevent_instance_group_fallback", Get: func(i Inventory) any { return i.PreventInstanceGroupFallback }},
})

func init() { identity.OnDeleteOrganization(deleteOfOrganization) }

// Changes 是要修改的 inventory 欄位，nil 表示不修改。
type Changes struct {
	Name, Description, Variables *string
	OrganizationID               *int64
	PreventInstanceGroupFallback *bool
}

// Apply 回傳套用變更後的 i。
func (ch Changes) Apply(i Inventory) Inventory {
	set(&i.Name, ch.Name)
	set(&i.Description, ch.Description)
	set(&i.Variables, ch.Variables)
	set(&i.OrganizationID, ch.OrganizationID)
	set(&i.PreventInstanceGroupFallback, ch.PreventInstanceGroupFallback)
	return i
}

func set[T any](dst, v *T) {
	if v != nil {
		*dst = *v
	}
}

// Service 存取 inventory、host 與 group，可以同時在多個 goroutine 中使用。寫入的方法的 actor 與稽核紀錄同
// identity.Service。
type Service struct{ conn store.Conn }

// New 建立 Service。conn 可以是連線池或交易。
func New(conn store.Conn) *Service { return &Service{conn: conn} }

// List 回傳符合查詢（以 Schema 組成）的一頁 inventory。
func (s *Service) List(ctx context.Context, q *query.Query, limit, offset int) ([]Counted, error) {
	return store.List[Counted](ctx, s.conn, q, inventoryColumns, limit, offset)
}

// Count 回傳符合查詢的 inventory 數。
func (s *Service) Count(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

// ByID 回傳 ids 中存在的 inventory。
func (s *Service) ByID(ctx context.Context, ids []int64) (map[int64]Counted, error) {
	out := map[int64]Counted{}
	if len(ids) == 0 {
		return out, nil
	}
	q := query.New(Schema)
	q.And(query.SQL(func(arg func(any) string, t string) string { return t + ".id = ANY (" + arg(ids) + "::bigint[])" }))
	items, err := s.List(ctx, q, -1, 0)
	for _, i := range items {
		out[i.ID] = i
	}
	return out, err
}

// Create 在交易 tx 中建立 i 描述的 inventory；i 的 ID 與時間欄位會被忽略。
func (s *Service) Create(ctx context.Context, tx pgx.Tx, actor *int64, i Inventory) (Inventory, error) {
	if err := validate(i.Name, i.Description, i.Variables).Err(); err != nil {
		return Inventory{}, err
	}
	row, err := db.New(tx).CreateInventory(ctx, db.CreateInventoryParams{
		Name: i.Name, Description: i.Description, OrganizationID: i.OrganizationID, Variables: i.Variables,
		PreventInstanceGroupFallback: i.PreventInstanceGroupFallback, ActorID: actor,
	})
	if err != nil {
		return Inventory{}, inventoryError(err, i.OrganizationID)
	}
	out := Inventory(row)
	return out, record(ctx, tx, actor, audit.Create, out, inventoryAudit.Values(out), out.OrganizationID)
}

// Lock 在交易 tx 中鎖住 inventory 並回傳最新的內容，給之後的 Update（以相同的 ch）或 Delete 使用。不存在時回傳
// core.ErrNotFound，ch 指定的組織不存在時是 organization 的欄位錯誤。鎖的順序是組織、inventory，與刪除組織相同。
func (s *Service) Lock(ctx context.Context, tx pgx.Tx, id int64, ch Changes) (Inventory, error) {
	q := db.New(tx)
	if ch.OrganizationID != nil {
		_, err := q.KeyShareOrganization(ctx, *ch.OrganizationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return Inventory{}, invalidPK("organization", *ch.OrganizationID)
		}
		if err != nil {
			return Inventory{}, err
		}
	}
	row, err := q.LockInventory(ctx, id)
	return Inventory(row), notFound(err)
}

// Update 對 cur 套用 ch。cur 必須是在交易 tx 中以相同的 ch 呼叫 Lock 的結果。
func (s *Service) Update(ctx context.Context, tx pgx.Tx, actor *int64, cur Inventory, ch Changes) (Inventory, error) {
	next := ch.Apply(cur)
	if err := validate(next.Name, next.Description, next.Variables).Err(); err != nil {
		return Inventory{}, err
	}
	row, err := db.New(tx).UpdateInventory(ctx, db.UpdateInventoryParams{
		ID: cur.ID, Name: next.Name, Description: next.Description, OrganizationID: next.OrganizationID, Variables: next.Variables,
		PreventInstanceGroupFallback: next.PreventInstanceGroupFallback, ActorID: actor,
	})
	if err != nil {
		return Inventory{}, inventoryError(err, next.OrganizationID)
	}
	out := Inventory(row)
	changes := inventoryAudit.Diff(cur, out)
	if len(changes) == 0 {
		return out, nil
	}
	orgs := []int64{cur.OrganizationID}
	if out.OrganizationID != cur.OrganizationID {
		orgs = append(orgs, out.OrganizationID)
	}
	return out, record(ctx, tx, actor, audit.Update, out, changes, orgs...)
}

// Delete 刪除 i 與它的 host、group。i 必須是在交易 tx 中呼叫 Lock 的結果。host 與 group 不逐筆記錄，inventory 的
// 紀錄中有它們的數量（ADR 0045）。
func (s *Service) Delete(ctx context.Context, tx pgx.Tx, actor *int64, i Inventory) error {
	return remove(ctx, tx, actor, i)
}

func remove(ctx context.Context, tx pgx.Tx, actor *int64, i Inventory) error {
	q := db.New(tx)
	jobs, err := q.ListActiveInventoryJobs(ctx, i.ID)
	if err != nil {
		return err
	}
	if len(jobs) > 0 {
		return core.JobsActive(audit.TypeJob, jobs)
	}
	n, err := q.CountInventoryContents(ctx, i.ID)
	if err != nil {
		return err
	}
	if _, err := q.DeleteInventory(ctx, i.ID); err != nil {
		return err
	}
	changes := inventoryAudit.Values(i)
	changes["total_hosts"], changes["total_groups"] = n.Hosts, n.Groups
	return record(ctx, tx, actor, audit.Delete, i, changes, i.OrganizationID)
}

// deleteOfOrganization 刪除組織下的 inventory 並記錄，見 identity.OnDeleteOrganization。
func deleteOfOrganization(ctx context.Context, tx pgx.Tx, actor *int64, orgID int64) error {
	rows, err := db.New(tx).LockOrganizationInventories(ctx, orgID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := remove(ctx, tx, actor, Inventory(row)); err != nil {
			return err
		}
	}
	return nil
}

func record(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, i Inventory, changes audit.Changes, orgs ...int64) error {
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeInventory, ID: i.ID, Name: i.Name},
		Organizations: orgs, Changes: changes,
	})
}

// validate 檢查 inventory、host 與 group 共同的欄位。
func validate(name, description, variables string) *core.ValidationError {
	ve := &core.ValidationError{}
	checkText(ve, "name", name, maxName)
	if name == "" {
		ve.AddField("name", "This field may not be blank.")
	}
	checkText(ve, "description", description, 0)
	if strings.ContainsRune(variables, 0) {
		ve.AddField("variables", "Null characters are not allowed.")
	} else if _, err := ParseVariables(variables); err != nil {
		ve.AddField("variables", err.Error())
	}
	return ve
}

func checkText(ve *core.ValidationError, field, v string, limit int) {
	switch {
	case strings.ContainsRune(v, 0):
		ve.AddField(field, "Null characters are not allowed.")
	case limit > 0 && utf8.RuneCountInString(v) > limit:
		ve.AddField(field, fmt.Sprintf("Ensure this field has no more than %d characters.", limit))
	}
}

func inventoryError(err error, orgID int64) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.ConstraintName {
		case "inventories_organization_id_name_key":
			return core.NonFieldError("Inventory with this Name and Organization already exists.")
		case "inventories_organization_id_fkey":
			return invalidPK("organization", orgID)
		}
	}
	return actorError(err)
}

// actorError 把 actor 不存在的外鍵錯誤轉成 core.ErrUnknownActor。
func actorError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" && core.IsActorConstraint(pgErr.ConstraintName) {
		return fmt.Errorf("%w (%s)", core.ErrUnknownActor, pgErr.ConstraintName)
	}
	return err
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrNotFound
	}
	return err
}

func invalidPK(field string, id int64) error {
	return core.FieldError(field, fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id))
}
