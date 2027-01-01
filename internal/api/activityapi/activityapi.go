// Package activityapi 是稽核紀錄（activity stream）的端點在 controller API 與 gateway API 共用的部分
// （ADR 0033）：查詢、可見範圍、判斷物件是否還存在，以及遮蔽敏感欄位。欄位名稱與表示由各 API 提供。
package activityapi

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
)

// FilterFirst 是稽核紀錄的 query.Schema.FilterFirst：符合的紀錄不超過這個數量時，先取出再排序。取出一萬筆
// 再排序仍在數十毫秒內，比 planner 估計錯誤時依 id 掃描整個資料表快（#77）。
//
// 超過這個數量或使用 count_disabled 時仍由 planner 決定，依 id 掃描時要掃過的資料列大約是資料表的筆數
// 乘以一頁的筆數除以符合的筆數：符合的紀錄很多時很快，只有符合的紀錄集中在資料表的一端、且排序從另一端
// 開始時才會慢。
const FilterFirst = 10000

// paths 是有詳細頁的物件類型的路徑；資料表的名稱也相同。
var paths = map[string]string{
	audit.TypeUser:           "users",
	audit.TypeOrganization:   "organizations",
	audit.TypeTeam:           "teams",
	audit.TypeToken:          "tokens",
	audit.TypeRoleDefinition: "role_definitions",
	audit.TypeCredential:     "credentials",
	audit.TypeInventory:      "inventories",
	audit.TypeHost:           "hosts",
	audit.TypeGroup:          "groups",

	audit.TypeExecutionEnvironment: "execution_environments",
	audit.TypeProject:              "projects",
	audit.TypeProjectUpdate:        "project_updates",
	audit.TypeJobTemplate:          "job_templates",
	audit.TypeJob:                  "jobs",
	audit.TypeAdHocCommand:         "ad_hoc_commands",
}

// ref 是紀錄中的一個物件。
type ref struct {
	typ string
	id  int64
}

// Entry 是列表中的一筆紀錄，以及其中哪些物件還存在。
type Entry struct {
	audit.Activity
	existing map[ref]bool // 同一頁的紀錄共用
}

// Server 提供一套 API 的稽核紀錄端點。
type Server struct {
	DB   store.Conn
	RBAC *rbac.Service
	// Path、ListName、DetailName、Schema、Fields 與 Render 見 resource.Resource。Schema 的 Table 必須是
	// audit.Table。
	Path, ListName, DetailName string
	Schema                     *query.Schema
	Fields                     []render.Field
	Render                     func(c *resource.Context, e Entry) any
}

// Resource 回傳唯讀的稽核紀錄資源。可見範圍也套用在以它為子資源的端點。
func (s *Server) Resource() *resource.Resource[Entry] {
	return &resource.Resource[Entry]{
		ListName: s.ListName, DetailName: s.DetailName, Path: s.Path,
		Schema: s.Schema, Fields: s.Fields,
		List:  s.list,
		Count: func(ctx context.Context, q *query.Query) (int64, error) { return store.Count(ctx, s.DB, q) },
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.VisibleActivity(ctx, identityapi.CurrentUser(ctx))
		},
		ID:     func(e Entry) int64 { return e.ID },
		Render: s.Render,
	}
}

func (s *Server) list(ctx context.Context, q *query.Query, limit, offset int) ([]Entry, error) {
	items, err := audit.List(ctx, s.DB, q, limit, offset)
	if err != nil {
		return nil, err
	}
	ids := map[string][]int64{}
	add := func(typ string, id *int64) {
		if id != nil {
			ids[typ] = append(ids[typ], *id)
		}
	}
	for _, a := range items {
		add(audit.TypeUser, a.ActorID)
		add(a.ObjectType, a.ObjectID)
		if a.RelatedType != nil {
			add(*a.RelatedType, a.RelatedID)
		}
		add(audit.TypeRoleDefinition, a.RoleID)
	}
	existing := map[ref]bool{}
	for typ, wanted := range ids {
		table, ok := paths[typ]
		if !ok {
			continue
		}
		rows, err := s.DB.Query(ctx, "SELECT id FROM "+table+" WHERE id = ANY ($1::bigint[])", wanted)
		if err != nil {
			return nil, err
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return nil, err
		}
		for _, id := range found {
			existing[ref{typ, id}] = true
		}
	}
	out := make([]Entry, len(items))
	for i, a := range items {
		out[i] = Entry{a, existing}
	}
	return out, nil
}

// URL 回傳 typ 的 id 的網址；物件不存在（已經刪除）、沒有 id 或沒有詳細頁時是空字串。
func (e Entry) URL(c *resource.Context, typ string, id *int64) string {
	if id == nil || !e.existing[ref{typ, *id}] {
		return ""
	}
	return identityapi.ObjectURL(c, paths[typ], *id)
}

// ExistingActor 回傳操作者的 id；系統或操作者已經刪除時為 nil。
func (e Entry) ExistingActor() *int64 {
	if e.ActorID == nil || !e.existing[ref{audit.TypeUser, *e.ActorID}] {
		return nil
	}
	return e.ActorID
}

// Actor 是 summary_fields 中的操作者：當時的帳號與姓名。使用者已經刪除時 ID 為 nil（輸出 null）。
type Actor struct {
	ID        *int64 `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

// ActorSummary 回傳操作者的摘要；系統的紀錄為 nil。
func (e Entry) ActorSummary() *Actor {
	if e.ActorID == nil {
		return nil
	}
	return &Actor{ID: e.ExistingActor(), Username: deref(e.ActorUsername), FirstName: deref(e.ActorFirstName), LastName: deref(e.ActorLastName)}
}

// MaskedChanges 回傳 changes，敏感欄位以 mask 取代：修改的紀錄是 [mask, mask]，其他是 mask。
func (e Entry) MaskedChanges(mask string) map[string]any {
	out := make(map[string]any, len(e.Changes))
	for name, v := range e.Changes {
		switch {
		case !audit.Sensitive(e.ObjectType, name):
			out[name] = v
		case e.Operation == audit.Update:
			out[name] = [2]string{mask, mask}
		default:
			out[name] = mask
		}
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
