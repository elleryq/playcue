package job

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// eventStats 是 playbook 結束時的事件，內容是每個 host 的統計。
const eventStats = "playbook_on_stats"

// maxName 是事件中名稱類欄位的長度上限（字元），同 AWX。
const maxName = 1024

// EventTable 回傳這種工作存放事件的資料表。
func (t Type) EventTable() string {
	switch t {
	case TypeJob:
		return "job_events"
	case TypeProjectUpdate:
		return "project_update_events"
	case TypeAdHocCommand:
		return "ad_hoc_command_events"
	}
	panic("job: unknown type " + string(t))
}

// Event 是執行期間的一個事件（ansible 的 callback event，或沒有對應事件的輸出）。
type Event struct {
	ID         int64           `db:"id"`
	JobID      int64           `db:"job_id"`
	Event      string          `db:"event"`
	Counter    int64           `db:"counter"` // 在工作中的順序，從 1 開始
	Data       json.RawMessage `db:"event_data"`
	Failed     bool            `db:"failed"`
	Changed    bool            `db:"changed"`
	UUID       string          `db:"uuid"`
	ParentUUID string          `db:"parent_uuid"`
	HostID     *int64          `db:"host_id"`
	HostName   string          `db:"host_name"`
	Playbook   string          `db:"playbook"`
	Play       string          `db:"play"`
	Task       string          `db:"task"`
	Role       string          `db:"role"`
	Stdout     string          `db:"stdout"`
	Verbosity  int64           `db:"verbosity"`
	StartLine  int64           `db:"start_line"`
	EndLine    int64           `db:"end_line"`
	Created    time.Time       `db:"created"`
	Modified   time.Time       `db:"modified"`

	// StdoutCut 表示 Stdout 只有前面的部分，DataOmitted 表示 Data 因為太大而沒有讀取，見 ListEvents。
	StdoutCut   bool `db:"stdout_cut"`
	DataOmitted bool `db:"data_omitted"`

	stats *stats // 只有還沒寫入的 playbook_on_stats 有
}

// EventInput 是執行端回報的事件，機密要先遮蔽。
type EventInput struct {
	Event      string
	Counter    int64
	UUID       string
	ParentUUID string
	Stdout     string
	Verbosity  int64
	StartLine  int64
	EndLine    int64
	Created    time.Time
	Data       map[string]any
}

// NewEvent 由執行端回報的內容產生要寫入的事件，規則同 AWX 的 _update_from_event_data。hosts 是 inventory 中 host
// 的名稱與 id。
func NewEvent(in EventInput, hosts map[string]int64) (Event, error) {
	if in.Data == nil {
		in.Data = map[string]any{}
	}
	for _, k := range []string{"play", "role", "task", "playbook"} {
		if s, ok := in.Data[k].(string); ok {
			in.Data[k] = truncate(s)
		}
	}
	data, err := json.Marshal(in.Data)
	if err != nil {
		return Event{}, fmt.Errorf("encode event data: %w", err)
	}
	name := func(key string) string {
		s, _ := in.Data[key].(string)
		return truncate(clean(strings.TrimSpace(s)))
	}
	e := Event{
		Event: truncate(clean(in.Event)), Counter: in.Counter, Data: data, UUID: clean(in.UUID), ParentUUID: clean(in.ParentUUID),
		HostName: name("host"), Playbook: name("playbook"), Play: name("play"), Task: name("task"), Role: name("role"),
		Stdout: clean(in.Stdout), Verbosity: in.Verbosity, StartLine: in.StartLine, EndLine: in.EndLine, Created: in.Created,
	}
	if len(e.UUID) > maxName || len(e.ParentUUID) > maxName {
		return Event{}, errors.New("event uuid is too long") // 超過索引的上限
	}
	if id, ok := hosts[e.HostName]; ok {
		e.HostID = &id
	}
	if e.Event == eventStats {
		e.stats = newStats(in.Data, hosts)
		e.Failed, e.Changed = e.stats.failed, e.stats.changed
		return e, nil
	}
	ignored, _ := in.Data["ignore_errors"].(bool)
	e.Failed = eventTypes[e.Event].failed && !ignored
	res, _ := in.Data["res"].(map[string]any)
	e.Changed, _ = res["changed"].(bool)
	return e, nil
}

// truncate 同 Django 的 Truncator.chars。
func truncate(s string) string {
	if len(s) <= maxName {
		return s
	}
	if r := []rune(s); len(r) > maxName {
		return string(r[:maxName-1]) + "…"
	}
	return s
}

// stats 是 playbook_on_stats 的內容。
type stats struct {
	hosts           []db.CreateJobHostSummaryParams
	counts          map[string]int
	artifacts       json.RawMessage // set_stats 的內容（JSON 物件），沒有時是 nil
	failed, changed bool
}

func newStats(data map[string]any, hosts map[string]int64) *stats {
	get := func(stat string) map[string]any { m, _ := data[stat].(map[string]any); return m }
	names := map[string]bool{}
	for _, stat := range []string{"changed", "dark", "failures", "ok", "processed", "skipped"} {
		for h := range get(stat) {
			names[h] = true
		}
	}
	s := &stats{counts: map[string]int{}}
	if a, _ := data["artifact_data"].(map[string]any); len(a) > 0 {
		s.artifacts, _ = json.Marshal(a) // data 已經編碼成功過
	}
	for _, h := range slices.Sorted(maps.Keys(names)) {
		n := func(stat string) int64 {
			v, _ := get(stat)[h].(json.Number)
			i, _ := v.Int64()
			return i
		}
		p := db.CreateJobHostSummaryParams{
			HostName: truncate(clean(h)), Changed: n("changed"), Dark: n("dark"), Failures: n("failures"), Ignored: n("ignored"),
			Ok: n("ok"), Processed: n("processed"), Rescued: n("rescued"), Skipped: n("skipped"),
		}
		if id, ok := hosts[h]; ok {
			p.HostID = &id
		}
		s.hosts = append(s.hosts, p)
		s.failed = s.failed || p.Dark > 0 || p.Failures > 0
		s.changed = s.changed || p.Changed > 0
		// 每個 host 只計入一種，後面的優先（AWX 的 create_host_status_counts）。
		status := ""
		for _, stat := range []string{"skipped", "ok", "changed", "failures", "dark"} {
			if _, ok := get(stat)[h]; ok {
				status = stat
			}
		}
		if status != "" {
			s.counts[status]++
		}
	}
	return s
}

// SaveEvents 寫入 worker 控制中的工作 j 的一批事件，不再由它控制時回傳 ErrState。結果不明時可以用同一批事件重試，
// 不會重複。第一次呼叫之前要先呼叫 PrepareEvents。
//
// 有 playbook_on_stats 時，一併寫入各種結果的 host 數量；工作是 job 時還有 set_stats 的內容與每個 host 的結果，並把 failed 與 changed
// 帶到上一層的事件，同 AWX。
func SaveEvents(ctx context.Context, conn store.Conn, j Job, workerID int64, events []Event) error {
	table := j.Type.EventTable()
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		if _, err := q.HoldRunningJob(ctx, db.HoldRunningJobParams{ID: j.ID, WorkerID: workerID}); errors.Is(err, pgx.ErrNoRows) {
			return ErrState
		} else if err != nil {
			return err
		}
		var b pgx.Batch
		for _, e := range events {
			b.Queue("INSERT INTO "+table+` (job_id, job_created, counter, event, event_data, failed, changed, uuid, parent_uuid, host_id,
				host_name, playbook, play, role, task, stdout, verbosity, start_line, end_line, created)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
				ON CONFLICT (job_id, counter, job_created) DO NOTHING`,
				j.ID, j.Created, e.Counter, e.Event, e.Data, e.Failed, e.Changed, e.UUID, e.ParentUUID, e.HostID,
				e.HostName, e.Playbook, e.Play, e.Role, e.Task, e.Stdout, e.Verbosity, e.StartLine, e.EndLine, e.Created)
		}
		var s *stats
		res := tx.SendBatch(ctx, &b)
		for _, e := range events {
			tag, err := res.Exec()
			if err != nil {
				return errors.Join(err, res.Close())
			}
			// 重試時已經寫入過的不再處理，否則 failed 與 changed 會再往上帶一層。
			if e.stats != nil && tag.RowsAffected() > 0 {
				s = e.stats
			}
		}
		if err := res.Close(); err != nil || s == nil {
			return err
		}
		return saveStats(ctx, tx, j, s)
	})
}

func saveStats(ctx context.Context, tx pgx.Tx, j Job, s *stats) error {
	q := db.New(tx)
	counts, err := json.Marshal(s.counts)
	if err != nil {
		return err
	}
	if err := q.SetHostStatusCounts(ctx, db.SetHostStatusCountsParams{ID: j.ID, HostStatusCounts: counts}); err != nil {
		return err
	}
	if j.Type != TypeJob {
		return nil
	}
	if s.artifacts != nil {
		if err := q.SaveJobArtifacts(ctx, db.SaveJobArtifactsParams{ID: j.ID, Artifacts: s.artifacts}); err != nil {
			return err
		}
	}
	for _, h := range s.hosts {
		h.JobID = j.ID
		if err := q.CreateJobHostSummary(ctx, h); err != nil {
			return err
		}
	}
	for _, column := range []string{"changed", "failed"} {
		_, err := tx.Exec(ctx, `UPDATE job_events SET `+column+` = true
			WHERE job_id = $1 AND job_created = $2 AND NOT `+column+` AND uuid <> '' AND uuid IN (
				SELECT parent_uuid FROM job_events WHERE job_id = $1 AND job_created = $2 AND `+column+`)`, j.ID, j.Created)
		if err != nil {
			return err
		}
	}
	return nil
}

// StdoutSize 回傳工作的輸出大小（位元組）。
func StdoutSize(ctx context.Context, conn store.Conn, j Job) (n int64, err error) {
	err = conn.QueryRow(ctx, `SELECT coalesce(sum(octet_length(stdout) + 1), 0)::bigint FROM `+j.Type.EventTable()+`
		WHERE job_id = $1 AND job_created = $2 AND stdout <> ''`, j.ID, j.Created).Scan(&n)
	return n, err
}

const (
	// stdoutPage、stdoutPageBytes 是 ReadStdout 每次讀取的上限。單一事件超過大小時單獨讀取。
	stdoutPage      = 500
	stdoutPageBytes = 4 << 20
)

// ReadStdout 依序把每個事件的輸出（加上換行）交給 f。分次讀取，f 執行時不占用資料庫連線。
func ReadStdout(ctx context.Context, conn store.Conn, j Job, f func(string) error) error {
	type row struct {
		ID, StartLine int64
		Stdout        string
	}
	last := row{StartLine: math.MinInt64}
	for {
		// octet_length 不必讀出內容；preceding 是這一頁中之前的大小。
		rows, err := conn.Query(ctx, `SELECT id, start_line, stdout FROM (
				SELECT id, start_line, stdout, sum(octet_length(stdout)) OVER (ORDER BY start_line, id) - octet_length(stdout) AS preceding
				FROM (SELECT id, start_line, stdout FROM `+j.Type.EventTable()+`
					WHERE job_id = $1 AND job_created = $2 AND stdout <> '' AND (start_line, id) > ($3, $4)
					ORDER BY start_line, id LIMIT $5) page) sized
			WHERE preceding = 0 OR preceding + octet_length(stdout) <= $6 ORDER BY start_line, id`,
			j.ID, j.Created, last.StartLine, last.ID, stdoutPage, stdoutPageBytes)
		if err != nil {
			return err
		}
		page, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil || len(page) == 0 {
			return err
		}
		for _, r := range page {
			if err := f(strings.ReplaceAll(r.Stdout+"\n", "\r\n", "\n")); err != nil {
				return err
			}
		}
		last = page[len(page)-1]
	}
}

type eventType struct {
	level  int
	label  string
	failed bool
}

// eventTypes 是已知的事件，內容同 AWX 的 BasePlaybookEvent.EVENT_TYPES。
var eventTypes = map[string]eventType{
	"runner_on_failed":                {3, "Host Failed", true},
	"runner_on_start":                 {3, "Host Started", false},
	"runner_on_ok":                    {3, "Host OK", false},
	"runner_on_error":                 {3, "Host Failure", true},
	"runner_on_skipped":               {3, "Host Skipped", false},
	"runner_on_unreachable":           {3, "Host Unreachable", true},
	"runner_on_no_hosts":              {3, "No Hosts Remaining", false},
	"runner_on_async_poll":            {3, "Host Polling", false},
	"runner_on_async_ok":              {3, "Host Async OK", false},
	"runner_on_async_failed":          {3, "Host Async Failure", true},
	"runner_item_on_ok":               {3, "Item OK", false},
	"runner_item_on_failed":           {3, "Item Failed", true},
	"runner_item_on_skipped":          {3, "Item Skipped", false},
	"runner_retry":                    {3, "Host Retry", false},
	"runner_on_file_diff":             {3, "File Difference", false},
	"playbook_on_start":               {0, "Playbook Started", false},
	"playbook_on_notify":              {2, "Running Handlers", false},
	"playbook_on_include":             {2, "Including File", false},
	"playbook_on_no_hosts_matched":    {2, "No Hosts Matched", false},
	"playbook_on_no_hosts_remaining":  {2, "No Hosts Remaining", false},
	"playbook_on_task_start":          {2, "Task Started", false},
	"playbook_on_vars_prompt":         {1, "Variables Prompted", false},
	"playbook_on_setup":               {2, "Gathering Facts", false},
	"playbook_on_import_for_host":     {2, "internal: on Import for Host", false},
	"playbook_on_not_import_for_host": {2, "internal: on Not Import for Host", false},
	"playbook_on_play_start":          {1, "Play Started", false},
	eventStats:                        {1, "Playbook Complete", false},
	"debug":                           {0, "Debug", false},
	"verbose":                         {0, "Verbose", false},
	"deprecated":                      {0, "Deprecated", false},
	"warning":                         {0, "Warning", false},
	"system_warning":                  {0, "System Warning", false},
	"error":                           {0, "Error", true},
}

// Level 是事件在 playbook、play、task、host 中的層級（0 到 3）。
func (e Event) Level() int { return eventTypes[e.Event].level }

// Label 是事件的顯示名稱，不含內容。
func (e Event) Label() string { return cmp.Or(eventTypes[e.Event].label, e.Event) }

// Display 是事件的顯示名稱，規則同 AWX 的 get_event_display2。
func (e Event) Display() string {
	label := e.Label()
	var data struct {
		Conditional any            `json:"is_conditional"`
		Res         map[string]any `json:"res"`
	}
	switch e.Event {
	case "playbook_on_play_start":
		if e.Play != "" {
			return label + " (" + e.Play + ")"
		}
		return label
	case "playbook_on_task_start", "runner_on_async_ok", "runner_on_ok", "runner_on_failed", "runner_on_async_failed":
		_ = json.Unmarshal(e.Data, &data) // 型別不符時視為沒有
	default:
		return label
	}
	if e.Event == "playbook_on_task_start" {
		switch {
		case e.Task == "":
			return label
		case data.Conditional == true:
			label = "Handler Notified"
		}
		if e.Role != "" {
			return label + " (" + e.Role + " | " + e.Task + ")"
		}
		return label + " (" + e.Task + ")"
	}
	res := data.Res
	if rc, _ := res["rc"].(float64); e.Event == "runner_on_async_ok" && (res["failed"] == true || rc != 0) {
		label = "Host Async Failed"
	}
	if e.Event == "runner_on_ok" || e.Event == "runner_on_failed" {
		inv, _ := res["invocation"].(map[string]any)
		module, _ := inv["module_name"].(string)
		if id, _ := res["ansible_job_id"].(string); id != "" && module == "async_status" {
			label = "Host Async Checking"
		} else if id != "" && module != "" {
			label = "Host Async Started"
		}
	}
	if (e.Event == "runner_on_failed" || e.Event == "runner_on_async_failed") && res["msg"] == "timed out" {
		label = "Host Async Timeout"
	}
	return label
}
