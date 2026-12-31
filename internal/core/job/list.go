package job

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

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

// HostEvents 是 host 的事件，加在 TypeJob 的 EventSchema 的查詢上。只有 host 已經有結果的 job（ADR 0053）。
func HostEvents(hostID int64) query.Cond { return hostEvents(oneHostSQL, hostID) }

// GroupEvents 同 HostEvents，是屬於 group 或它任何一層子 group 的 host。
func GroupEvents(groupID int64) query.Cond { return hostEvents(inventory.AllGroupHostsSQL, groupID) }

// HostResults 是 host 的結果，加在 HostSummarySchema 的查詢上。
func HostResults(hostID int64) query.Cond { return hostResults(oneHostSQL, hostID) }

// GroupResults 同 HostResults，是屬於 group 或它任何一層子 group 的 host。
func GroupResults(groupID int64) query.Cond { return hostResults(inventory.AllGroupHostsSQL, groupID) }

func oneHostSQL(id string) string { return "SELECT " + id + "::bigint" }

func hostResults(hosts func(id string) string, id int64) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string { return t + ".host_id IN (" + hosts(arg(id)) + ")" })
}

func hostEvents(hosts func(id string) string, id int64) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		in := hosts(arg(id))
		from := " FROM job_host_summaries hs JOIN unified_jobs hj ON hj.id = hs.job_id WHERE hs.host_id IN (" + in + ")"
		// 建立時間的範圍讓查詢只讀取需要的分割：在開始執行時就可以排除其他的。
		return t + ".host_id IN (" + in + ") AND (" + t + ".job_id, " + t + ".job_created) IN (SELECT hj.id, hj.created" + from + ")" +
			" AND " + t + ".job_created BETWEEN (SELECT min(hj.created)" + from + ") AND (SELECT max(hj.created)" + from + ")"
	})
}

const (
	// StdoutPreview 是沒有要求完整內容時，Stdout 最多讀取的字元數；AWX 的 EVENT_STDOUT_MAX_BYTES_DISPLAY 再加一個，
	// 讓呼叫端知道有沒有超過。
	StdoutPreview = 1025
	// EventPageBytes 是一頁事件的內容的大小上限。
	EventPageBytes = 32 << 20
)

// EventOptions 決定 ListEvents 讀取多少內容。
type EventOptions struct {
	// Full 為 false 時，Stdout 只讀取前 StdoutPreview 個字元；playbook_on_* 事件例外（ad hoc command 沒有例外），同 AWX。
	Full bool
	// MaxBytes 大於 0 時，累計大小超過它之後的事件只有 Stdout 的前面部分，Data 是空的物件。
	MaxBytes int64
}

// ListEvents 回傳符合查詢（EventSchema）的一頁事件。
func ListEvents(ctx context.Context, conn store.Conn, q *query.Query, o EventOptions, limit, offset int) ([]Event, error) {
	// 先取得大小（不必讀出內容），再決定讀取哪些內容。
	type item struct {
		ID         int64     `db:"id"`
		JobCreated time.Time `db:"job_created"`
		Event      string    `db:"event"`
		StdoutSize int64     `db:"stdout_size"`
		DataSize   int64     `db:"data_size"`
	}
	items, err := store.List[item](ctx, conn, q, `{t}.id, {t}.job_created, {t}.event, octet_length({t}.stdout) AS stdout_size,
		octet_length({t}.event_data::text) AS data_size`, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	table := q.Schema().Table
	var (
		total               int64
		ids, full, withData = make([]int64, len(items)), []int64{}, []int64{}
		created             = make([]time.Time, len(items))
	)
	for i, it := range items {
		ids[i], created[i] = it.ID, it.JobCreated
		whole := o.Full || q.Schema() != eventSchemas[TypeAdHocCommand] && strings.HasPrefix(it.Event, "playbook_on")
		size := it.DataSize
		if whole {
			size += it.StdoutSize
		}
		if o.MaxBytes > 0 && total+size > o.MaxBytes {
			continue
		}
		total += size
		withData = append(withData, it.ID)
		if whole {
			full = append(full, it.ID)
		}
	}
	// job_created 讓查詢只讀取需要的分割。
	rows, err := conn.Query(ctx, `SELECT id, job_id, event, counter, failed, changed, uuid, parent_uuid, host_id, host_name, playbook, play, task,
			role, verbosity, start_line, end_line, created, modified,
			CASE WHEN id = ANY($3) THEN stdout ELSE left(stdout, $5) END AS stdout,
			id <> ALL($3) AND length(left(stdout, $5)) = $5 AS stdout_cut,
			CASE WHEN id = ANY($4) THEN event_data ELSE '{}' END AS event_data, id <> ALL($4) AS data_omitted
		FROM `+strings.ReplaceAll(table, "{t}", "")+` WHERE id = ANY($1) AND job_created = ANY($2)`,
		ids, created, full, withData, StdoutPreview)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByName[Event])
	if err != nil {
		return nil, err
	}
	slices.SortFunc(found, func(a, b Event) int { return cmp.Compare(slices.Index(ids, a.ID), slices.Index(ids, b.ID)) })
	return found, nil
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
