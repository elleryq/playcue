// Package audit 記錄稽核紀錄（activity stream，ADR 0033）。
//
// 寫入資料的方法（core、auth）在同一個交易中以 Record 記錄：變更失敗時沒有紀錄，紀錄寫入失敗時變更
// 也失敗。每種物件以 Schema 宣告要記錄的欄位，沒有宣告的欄位不會記錄。
//
// 內容與 API 的格式無關，由各 API 轉換。可見範圍在 rbac.VisibleActivity。
package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/store/db"
)

// Operation 是紀錄的操作，與上游的 activity stream 相同。
type Operation string

// 操作的種類。
const (
	Create       Operation = "create"
	Update       Operation = "update"
	Delete       Operation = "delete"
	Associate    Operation = "associate"
	Disassociate Operation = "disassociate"
)

// 物件類型。RBAC 的資源類型（rbac.TypeOrganization 等）使用相同的名稱。
const (
	TypeUser           = "user"
	TypeOrganization   = "organization"
	TypeTeam           = "team"
	TypeToken          = "token"
	TypeRoleDefinition = "role_definition"
	TypeSession        = "session"
	TypeCredential     = "credential"
	TypeInventory      = "inventory"
	TypeHost           = "host"
	TypeGroup          = "group"
	TypeSetting        = "setting" // 沒有 id，Name 是設定的名稱

	TypeExecutionEnvironment = "execution_environment"
	TypeProject              = "project"
	TypeProjectUpdate        = "project_update"
	TypeJobTemplate          = "job_template"
	TypeJob                  = "job"
	TypeAdHocCommand         = "ad_hoc_command"
)

// Object 是紀錄中的物件與它當時的名稱。
type Object struct {
	Type string
	ID   int64 // 0 表示沒有 id（session、設定）
	Name string
}

// Role 是指派的角色與它當時的名稱。
type Role struct {
	ID   int64
	Name string
}

// Entry 是一筆要寫入的紀錄。
type Entry struct {
	Operation Operation
	Object    Object
	// Related 與 Role 給指派、撤銷角色使用：角色所在的物件（全域角色時是角色本身）與角色。
	Related *Object
	Role    *Role
	// Organizations 是物件當時所屬的組織，Subject 是紀錄關於哪個使用者（0 表示沒有）；兩者決定誰看得到。
	Organizations []int64
	Subject       int64
	// Inventory 是 host 或 group 所屬的 inventory（0 表示沒有）：看得到 inventory 就看得到這筆紀錄。
	Inventory int64
	Changes   Changes
}

type nodeKey struct{}

// WithNode 把處理請求的節點名稱放進 context，由 Record 寫入紀錄。
func WithNode(ctx context.Context, node string) context.Context {
	return context.WithValue(ctx, nodeKey{}, node)
}

// Record 在變更的交易 tx 中寫入一筆紀錄。actor 是操作者的 id，nil 表示系統（例如 CLI）；操作者當時的
// 帳號與姓名由資料庫讀出，所以刪除操作者自己時要在刪除之前記錄。actor 不存在時回傳
// core.ErrUnknownActor。
//
// 回傳錯誤時呼叫端要讓交易失敗。
func Record(ctx context.Context, tx pgx.Tx, actor *int64, e Entry) error {
	p, err := params(ctx, actor, e)
	if err != nil {
		return err
	}
	n, err := db.New(tx).RecordActivity(ctx, p)
	if err != nil {
		return fmt.Errorf("record activity: %w", err)
	}
	if n == 0 {
		return core.ErrUnknownActor
	}
	return nil
}

// recordBatch 是 RecordAll 一次送出的筆數。
const recordBatch = 500

// RecordAll 依序記錄 entries，結果同逐筆呼叫 Record，但分批送出，不必每筆等待一次來回。
func RecordAll(ctx context.Context, tx pgx.Tx, actor *int64, entries []Entry) error {
	for chunk := range slices.Chunk(entries, recordBatch) {
		var q queue
		for _, e := range chunk {
			p, err := params(ctx, actor, e)
			if err != nil {
				return err
			}
			if _, err := db.New(&q).RecordActivity(ctx, p); err != nil {
				return err
			}
		}
		var missing bool
		for _, query := range q.QueuedQueries {
			query.Exec(func(tag pgconn.CommandTag) error {
				missing = missing || tag.RowsAffected() == 0
				return nil
			})
		}
		if err := tx.SendBatch(ctx, &q.Batch).Close(); err != nil {
			return fmt.Errorf("record activity: %w", err)
		}
		if missing {
			return core.ErrUnknownActor
		}
	}
	return nil
}

// queue 讓 sqlc 產生的 Exec 查詢排入 pgx.Batch，而不是立即執行。
type queue struct {
	pgx.Batch
	db.DBTX // nil：只能用於 Exec
}

func (q *queue) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.Queue(sql, args...)
	return pgconn.CommandTag{}, nil
}

func params(ctx context.Context, actor *int64, e Entry) (db.RecordActivityParams, error) {
	node, _ := ctx.Value(nodeKey{}).(string)
	changes := e.Changes
	if changes == nil {
		changes = Changes{}
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return db.RecordActivityParams{}, fmt.Errorf("encode activity changes: %w", err)
	}
	p := db.RecordActivityParams{
		Operation: string(e.Operation), Node: node, ActorID: actor,
		ObjectType: e.Object.Type, ObjectID: optionalID(e.Object.ID), ObjectName: e.Object.Name,
		OrganizationIds: e.Organizations, SubjectUserID: optionalID(e.Subject),
		InventoryID: optionalID(e.Inventory), Changes: raw,
	}
	if p.OrganizationIds == nil {
		p.OrganizationIds = []int64{}
	}
	if e.Related != nil {
		p.RelatedType, p.RelatedID, p.RelatedName = &e.Related.Type, optionalID(e.Related.ID), &e.Related.Name
	}
	if e.Role != nil {
		p.RoleID, p.RoleName = &e.Role.ID, &e.Role.Name
	}
	return p, nil
}

func optionalID(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}
