package job

import (
	"context"
	"time"

	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
)

// eventSchemas 是各種工作的事件可以篩選、排序與搜尋的欄位。
var eventSchemas = map[Type]*query.Schema{
	TypeJob:           eventSchema(TypeJob, "JobEvent", "job_event", "job", "start_line"),
	TypeProjectUpdate: eventSchema(TypeProjectUpdate, "ProjectUpdateEvent", "project_update_event", "project_update", "id"),
	// AWX 的預設排序是由新到舊。
	TypeAdHocCommand: eventSchema(TypeAdHocCommand, "AdHocCommandEvent", "ad_hoc_command_event", "ad_hoc_command", "-id"),
}

// EventSchema 回傳這種工作的事件可以篩選、排序與搜尋的欄位。
func EventSchema(t Type) *query.Schema { return eventSchemas[t] }

func eventSchema(t Type, model, typ, parent, order string) *query.Schema {
	column := func(name string, typ query.Type) query.Field {
		return query.Field{Name: name, Column: "{t}." + name, Type: typ}
	}
	fields := []query.Field{
		column("id", query.Int),
		{Name: parent, Column: "{t}.job_id", Type: query.Int},
		column("event", query.String), column("counter", query.Int),
		column("failed", query.Bool), column("changed", query.Bool), column("uuid", query.String),
		column("stdout", query.String), column("verbosity", query.Int),
		column("start_line", query.Int), column("end_line", query.Int),
		column("created", query.Time), column("modified", query.Time),
	}
	if t != TypeProjectUpdate {
		fields = append(fields, column("host_name", query.String), inventory.HostRef("host", "host_id"))
	}
	if t != TypeAdHocCommand {
		fields = append(fields, column("playbook", query.String), column("play", query.String),
			column("task", query.String), column("role", query.String))
	}
	if t == TypeJob {
		fields = append(fields, column("parent_uuid", query.String))
	}
	return &query.Schema{
		Model: model, Type: typ, Table: t.EventTable() + " {t}", Fields: fields,
		Search: []string{"stdout"}, Order: []string{order},
	}
}

// EventsOf 是工作 j 的事件，加在 EventSchema 的查詢上。包含分割的欄位，只讀取一個分割。
func EventsOf(j Job) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		return t + ".job_id = " + arg(j.ID) + " AND " + t + ".job_created = " + arg(j.Created)
	})
}

// EventChildren 是工作 j 中 uuid 的下一層事件，加在 EventSchema 的查詢上。
func EventChildren(j Job, uuid string) query.Cond {
	if uuid == "" {
		return query.False()
	}
	return query.And(EventsOf(j), query.SQL(func(arg func(any) string, t string) string {
		return t + ".parent_uuid = " + arg(uuid)
	}))
}

const eventColumns = `{t}.id, {t}.job_id, {t}.event, {t}.counter, {t}.event_data, {t}.failed, {t}.changed, {t}.uuid, {t}.parent_uuid,
	{t}.host_id, {t}.host_name, {t}.playbook, {t}.play, {t}.task, {t}.role, {t}.stdout, {t}.verbosity, {t}.start_line, {t}.end_line,
	{t}.created, {t}.modified`

// ListEvents 回傳符合查詢（EventSchema）的一頁事件。
func ListEvents(ctx context.Context, conn store.Conn, q *query.Query, limit, offset int) ([]Event, error) {
	return store.List[Event](ctx, conn, q, eventColumns, limit, offset)
}

// HostSummary 是一個 host 在 playbook 中的結果。
type HostSummary struct {
	ID        int64     `db:"id"`
	JobID     int64     `db:"job_id"`
	HostID    *int64    `db:"host_id"`
	HostName  string    `db:"host_name"`
	Changed   int64     `db:"changed"`
	Dark      int64     `db:"dark"` // 連不到
	Failures  int64     `db:"failures"`
	Ignored   int64     `db:"ignored"`
	OK        int64     `db:"ok"`
	Processed int64     `db:"processed"`
	Rescued   int64     `db:"rescued"`
	Skipped   int64     `db:"skipped"`
	Failed    bool      `db:"failed"`
	Created   time.Time `db:"created"`
	Modified  time.Time `db:"modified"`
}

// HostSummarySchema 是 host 結果可以篩選、排序與搜尋的欄位。
var HostSummarySchema = &query.Schema{
	Model: "JobHostSummary", Type: "job_host_summary", Table: "job_host_summaries {t}",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "job", Column: "{t}.job_id", Type: query.Int},
		inventory.HostRef("host", "host_id"),
		{Name: "host_name", Column: "{t}.host_name", Type: query.String},
		{Name: "changed", Column: "{t}.changed", Type: query.Int},
		{Name: "dark", Column: "{t}.dark", Type: query.Int},
		{Name: "failures", Column: "{t}.failures", Type: query.Int},
		{Name: "ignored", Column: "{t}.ignored", Type: query.Int},
		{Name: "ok", Column: "{t}.ok", Type: query.Int},
		{Name: "processed", Column: "{t}.processed", Type: query.Int},
		{Name: "rescued", Column: "{t}.rescued", Type: query.Int},
		{Name: "skipped", Column: "{t}.skipped", Type: query.Int},
		{Name: "failed", Column: "{t}.failed", Type: query.Bool},
		{Name: "created", Column: "{t}.created", Type: query.Time},
		{Name: "modified", Column: "{t}.modified", Type: query.Time},
	},
	Search: []string{"host_name"},
	Order:  []string{"-id"},
}

// ListHostSummaries 回傳符合查詢（HostSummarySchema）的一頁結果。
func ListHostSummaries(ctx context.Context, conn store.Conn, q *query.Query, limit, offset int) ([]HostSummary, error) {
	return store.List[HostSummary](ctx, conn, q, `{t}.id, {t}.job_id, {t}.host_id, {t}.host_name, {t}.changed, {t}.dark, {t}.failures,
		{t}.ignored, {t}.ok, {t}.processed, {t}.rescued, {t}.skipped, {t}.failed, {t}.created, {t}.modified`, limit, offset)
}
