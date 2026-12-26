package audit

import (
	"context"
	"encoding/json"
	"time"

	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// Activity 是一筆已寫入的紀錄。
type Activity struct {
	ID             int64                      `db:"id"`
	Timestamp      time.Time                  `db:"timestamp"`
	Operation      Operation                  `db:"operation"`
	Node           string                     `db:"node"`
	ActorID        *int64                     `db:"actor_id"` // nil 表示系統
	ActorUsername  *string                    `db:"actor_username"`
	ActorFirstName *string                    `db:"actor_first_name"`
	ActorLastName  *string                    `db:"actor_last_name"`
	ObjectType     string                     `db:"object_type"`
	ObjectID       *int64                     `db:"object_id"`
	ObjectName     string                     `db:"object_name"`
	RelatedType    *string                    `db:"related_type"`
	RelatedID      *int64                     `db:"related_id"`
	RelatedName    *string                    `db:"related_name"`
	RoleID         *int64                     `db:"role_id"`
	RoleName       *string                    `db:"role_name"`
	Changes        map[string]json.RawMessage `db:"changes"`
}

const activityColumns = "{t}.id, {t}.timestamp, {t}.operation, {t}.node, " +
	"{t}.actor_id, {t}.actor_username, {t}.actor_first_name, {t}.actor_last_name, " +
	"{t}.object_type, {t}.object_id, {t}.object_name, {t}.related_type, {t}.related_id, {t}.related_name, " +
	"{t}.role_id, {t}.role_name, {t}.changes"

// Table 是紀錄的資料表，給各 API 的 query.Schema 使用。
const Table = "activity_stream {t}"

// List 回傳符合查詢的一頁紀錄。q 的 Schema 由各 API 定義（欄位名稱不同），Table 必須是 Table。
func List(ctx context.Context, conn db.DBTX, q *query.Query, limit, offset int) ([]Activity, error) {
	return store.List[Activity](ctx, conn, q, activityColumns, limit, offset)
}

// ActorField 是操作者的篩選欄位。只能以 id 與當時的帳號篩選，避免以條件猜出看不到的 email 等欄位。
// 操作者的欄位在同一列，以 query.Relation.Embedded 直接比較：以 id 與帳號的 exact、in 篩選和排序可以使用
// 索引（#82），iexact、icontains 等不行。
func ActorField(name string) query.Field {
	return query.Field{
		Name: name, Column: "{t}.actor_id", Type: query.Ref,
		Relation: &query.Relation{
			Schema: &query.Schema{
				Model: "User", Type: "user",
				Fields: []query.Field{
					{Name: "id", Column: "{t}.id", Type: query.Int},
					{Name: "username", Column: "{t}.username", Type: query.String},
				},
			},
			Embedded: []query.Embedded{{
				Columns: map[string]string{"{t}.id": "{t}.actor_id", "{t}.username": "{t}.actor_username"},
			}},
		},
	}
}

// ObjectIs 是紀錄的物件或關聯物件為 typ 的 id 的條件。
func ObjectIs(typ string, id int64) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		ty, v := arg(typ), arg(id)
		return "(" + t + ".object_type = " + ty + " AND " + t + ".object_id = " + v + ")" +
			" OR (" + t + ".related_type = " + ty + " AND " + t + ".related_id = " + v + ")"
	})
}

// AboutInventory 是與 inventory 有關的紀錄：inventory 本身，以及它的 host 與 group（包含已經刪除的）。
func AboutInventory(id int64) query.Cond {
	return query.Or(ObjectIs(TypeInventory, id), query.SQL(func(arg func(any) string, t string) string {
		return t + ".inventory_id = " + arg(id)
	}))
}

// AboutUser 是與使用者有關的紀錄：物件、關聯物件、所屬的使用者（例如他的 token）或操作者是他。
func AboutUser(id int64) query.Cond {
	return query.Or(ObjectIs(TypeUser, id), query.SQL(func(arg func(any) string, t string) string {
		v := arg(id)
		return t + ".subject_user_id = " + v + " OR " + t + ".actor_id = " + v
	}))
}
