package job_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

// running 建立 worker 控制中、執行中的工作，created 是建立時間。
func running(t *testing.T, pool *pgxpool.Pool, worker int64, typ job.Type, created time.Time) job.Job {
	t.Helper()
	id := waiting(t, pool, worker)
	_, err := pool.Exec(t.Context(), "UPDATE unified_jobs SET type = $2, created = $3 WHERE id = $1", id, string(typ), created)
	must(t, err)
	j, err := job.Claim(t.Context(), pool, id, worker, "unit-"+j2s(id))
	must(t, err)
	must(t, job.PrepareEvents(t.Context(), pool, j))
	return j
}

func j2s(id int64) string { b, _ := json.Marshal(id); return string(b) }

func newEvent(t *testing.T, counter int64, event, uuid, parent, data string, hosts map[string]int64) job.Event {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	must(t, dec.Decode(&m))
	e, err := job.NewEvent(job.EventInput{
		Event: event, Counter: counter, UUID: uuid, ParentUUID: parent, Data: m, Created: time.Now(),
		Stdout: "line " + j2s(counter) + "\r\nnext", StartLine: 2 * (counter - 1), EndLine: 2 * counter,
	}, hosts)
	must(t, err)
	return e
}

func events(t *testing.T, pool *pgxpool.Pool, j job.Job) []job.Event {
	t.Helper()
	q := query.New(job.EventSchema(j.Type))
	q.And(job.EventsOf(j))
	es, err := job.ListEvents(t.Context(), pool, q, job.EventOptions{Full: true}, -1, 0)
	must(t, err)
	return es
}

func newHost(t *testing.T, pool *pgxpool.Pool, name string) (id int64) {
	t.Helper()
	must(t, pool.QueryRow(t.Context(), `WITH o AS (INSERT INTO organizations (name) VALUES ('org-' || $1) RETURNING id),
		i AS (INSERT INTO inventories (name, organization_id) SELECT 'inv', id FROM o RETURNING id)
		INSERT INTO hosts (name, inventory_id) SELECT $1, id FROM i RETURNING id`, name).Scan(&id))
	return id
}

func TestSaveEvents(t *testing.T) {
	pool := migrated.NewPool(t)
	w := newWorker(t, pool)
	web := newHost(t, pool, "web")
	gone := newHost(t, pool, "gone")
	_, err := pool.Exec(t.Context(), "DELETE FROM hosts WHERE id = $1", gone)
	must(t, err)
	hosts := map[string]int64{"web": web, "gone": gone}
	j := running(t, pool, w, job.TypeJob, time.Now())

	first := []job.Event{
		newEvent(t, 1, "playbook_on_start", "p", "", `{"playbook": "site.yml"}`, hosts),
		newEvent(t, 2, "playbook_on_play_start", "play", "p", `{"playbook": "site.yml", "play": "all"}`, hosts),
		newEvent(t, 3, "playbook_on_task_start", "task1", "play", `{"play": "all", "task": "one", "role": "r"}`, hosts),
		newEvent(t, 4, "runner_on_ok", "r1", "task1", `{"host": "web", "task": "one", "res": {"changed": true, "n": 12345678901234567890}}`, hosts),
		newEvent(t, 5, "playbook_on_task_start", "task2", "play", `{"task": "two"}`, hosts),
		newEvent(t, 6, "runner_on_failed", "r2", "task2", `{"host": "gone", "ignore_errors": true, "res": {"msg": "a\u0000b"}}`, hosts),
		newEvent(t, 7, "runner_on_failed", "r3", "task2", `{"host": "other", "res": "text"}`, hosts),
	}
	last := []job.Event{newEvent(t, 8, "playbook_on_stats", "stats", "p", `{
		"ok": {"web": 2, "gone": 1}, "changed": {"web": 1}, "failures": {"other": 1}, "ignored": {"gone": 1}, "processed": {"web": 1, "gone": 1, "other": 1},
		"artifact_data": {"version": 12345678901234567890}}`, hosts)}
	_, err = pool.Exec(t.Context(), `INSERT INTO jobs (id, job_type, playbook, scm_branch, forks, host_limit, verbosity, extra_vars, job_tags,
		skip_tags, start_at_task, force_handlers, become_enabled, diff_mode, allow_simultaneous, timeout, credential_count)
		VALUES ($1, 'run', 'site.yml', '', 0, '', 0, '', '', '', '', false, false, false, false, 0, 0)`, j.ID)
	must(t, err)
	must(t, job.SaveEvents(t.Context(), pool, j, w, first))
	must(t, job.SaveEvents(t.Context(), pool, j, w, first)) // 結果不明時重試
	must(t, job.SaveEvents(t.Context(), pool, j, w, last))
	must(t, job.SaveEvents(t.Context(), pool, j, w, last))

	got := events(t, pool, j)
	if len(got) != 8 {
		t.Fatalf("events = %d, want 8", len(got))
	}
	// failed、changed 只帶到上一層，同 AWX。
	flags := map[string][2]bool{
		"p": {true, true}, "play": {}, "task1": {false, true}, "r1": {false, true}, "task2": {true, false}, "r2": {}, "r3": {true, false}, "stats": {true, true},
	}
	for _, e := range got {
		if want := flags[e.UUID]; e.Failed != want[0] || e.Changed != want[1] {
			t.Errorf("%s: failed, changed = %v, %v, want %v", e.UUID, e.Failed, e.Changed, want)
		}
	}
	if e := got[3]; e.HostName != "web" || e.HostID == nil || *e.HostID != web || e.Task != "one" || !strings.Contains(string(e.Data), "12345678901234567890") {
		t.Errorf("runner event = %+v", e)
	}
	if e := got[2]; e.Display() != "Task Started (r | one)" || e.Level() != 2 {
		t.Errorf("display = %q, level = %d", e.Display(), e.Level())
	}

	var counts map[string]int
	must(t, json.Unmarshal(get(t, pool, j.ID).HostStatusCounts, &counts))
	if len(counts) != 3 || counts["changed"] != 1 || counts["ok"] != 1 || counts["failures"] != 1 {
		t.Errorf("host status counts = %v", counts)
	}
	var artifacts string
	must(t, pool.QueryRow(t.Context(), "SELECT artifacts FROM jobs WHERE id = $1", j.ID).Scan(&artifacts))
	if artifacts != `{"version": 12345678901234567890}` {
		t.Errorf("artifacts = %s", artifacts)
	}
	q := query.New(job.HostSummarySchema)
	sums, err := job.ListHostSummaries(t.Context(), pool, q, -1, 0)
	must(t, err)
	if len(sums) != 3 {
		t.Fatalf("summaries = %+v", sums)
	}
	for _, s := range sums {
		if hasHost := s.HostID != nil; hasHost != (s.HostName == "web") || s.Failed != (s.HostName == "other") {
			t.Errorf("summary = %+v", s)
		}
	}

	// 不再控制工作時不能寫入。
	must(t, job.Finish(t.Context(), pool, j.ID, w, job.Outcome{Status: job.Successful}, nil))
	if err := job.SaveEvents(t.Context(), pool, j, w, first); !errors.Is(err, job.ErrState) {
		t.Errorf("save after finish = %v, want ErrState", err)
	}
}

func TestStdout(t *testing.T) {
	pool := migrated.NewPool(t)
	w := newWorker(t, pool)
	j := running(t, pool, w, job.TypeProjectUpdate, time.Now())
	const n = 1201 // 超過兩頁
	batch := make([]job.Event, 0, n)
	var want strings.Builder
	for i := range int64(n) {
		batch = append(batch, newEvent(t, i+1, "verbose", "u"+j2s(i), "", `{}`, nil))
		want.WriteString("line " + j2s(i+1) + "\nnext\n")
	}
	batch[5].Stdout = ""
	must(t, job.SaveEvents(t.Context(), pool, j, w, batch))
	var got strings.Builder
	must(t, job.ReadStdout(t.Context(), pool, j, func(s string) error { got.WriteString(s); return nil }))
	if exp := strings.Replace(want.String(), "line 6\nnext\n", "", 1); got.String() != exp {
		t.Errorf("stdout differs: %d bytes, want %d", got.Len(), len(exp))
	}
	size, err := job.StdoutSize(t.Context(), pool, j)
	must(t, err)
	if size != int64(got.Len()+n-1) { // 每個事件多一個 \r
		t.Errorf("size = %d, output = %d", size, got.Len())
	}
	if len(events(t, pool, j)) != n {
		t.Error("events are missing")
	}
}

func partitions(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var s string
	must(t, pool.QueryRow(t.Context(), `SELECT coalesce(string_agg(c.relname, ' ' ORDER BY c.relname), '')
		FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class p ON p.oid = i.inhparent WHERE p.relkind = 'p'`).Scan(&s))
	return s
}

func TestCleaner(t *testing.T) {
	pool := migrated.NewPool(t)
	w := newWorker(t, pool)
	now := time.Now().UTC()
	old, recent := now.AddDate(0, 0, -40), now.AddDate(0, 0, -10)
	save := func(typ job.Type, created time.Time, finish bool) job.Job {
		t.Helper()
		j := running(t, pool, w, typ, created)
		must(t, job.SaveEvents(t.Context(), pool, j, w, []job.Event{newEvent(t, 1, "verbose", "u", "", "{}", nil)}))
		if finish {
			must(t, job.Finish(t.Context(), pool, j.ID, w, job.Outcome{Status: job.Successful}, nil))
		}
		return j
	}
	older := save(job.TypeJob, old.AddDate(0, 0, -1), true)
	oldDone, oldRunning := save(job.TypeJob, old, true), save(job.TypeAdHocCommand, old, false)
	recentDone, today := save(job.TypeJob, recent, true), save(job.TypeJob, now, true)

	days, retentionErr := int64(0), error(nil)
	c := &job.Cleaner{Conn: pool, Logger: slog.New(slog.DiscardHandler), Retention: func(context.Context) (int64, error) { return days, retentionErr }}
	clean := func(wantJobs int64, wantPartitions int) {
		t.Helper()
		jobs, parts, err := c.Clean(t.Context())
		if err != nil || jobs != wantJobs || parts != wantPartitions {
			t.Errorf("Clean = %d, %d, %v, want %d, %d", jobs, parts, err, wantJobs, wantPartitions)
		}
	}
	clean(0, 0) // 永久保留
	days = 30
	clean(2, 2)
	day := func(d time.Time) string { return d.Format("20060102") }
	want := "ad_hoc_command_events_p" + day(old) + " job_events_p" + day(recent) + " job_events_p" + day(now)
	if got := partitions(t, pool); got != want {
		t.Errorf("partitions = %s, want %s", got, want)
	}
	if j, err := job.ByID(t.Context(), pool, []int64{older.ID, oldDone.ID, oldRunning.ID, recentDone.ID, today.ID}); err != nil || len(j) != 3 {
		t.Errorf("jobs = %v, %v", j, err)
	}

	// 分割使用中時只等待一個，其他的也留到下一輪；今天的分割一律保留。
	must(t, job.PrepareEvents(t.Context(), pool, job.Job{Type: job.TypeJob, Created: recent.AddDate(0, 0, -1)}))
	_, err := pool.Exec(t.Context(), "DELETE FROM unified_jobs WHERE id = ANY($1)", []int64{recentDone.ID, today.ID})
	must(t, err)
	tx, err := pool.Begin(t.Context())
	must(t, err)
	_, err = tx.Exec(t.Context(), "SELECT count(*) FROM job_events")
	must(t, err)
	begin := time.Now()
	clean(0, 0)
	if d := time.Since(begin); d > 3500*time.Millisecond { // 每一個最多等 2 秒
		t.Errorf("Clean waited %s for partitions in use", d)
	}
	must(t, tx.Rollback(t.Context()))
	retentionErr = errors.New("invalid setting") // 不影響分割
	if _, parts, err := c.Clean(t.Context()); err == nil || parts != 2 {
		t.Errorf("Clean with invalid retention = %d, %v", parts, err)
	}
}

// 多個 worker 同時建立同一個分割，其他工作正在寫入時不必等待。
func TestPrepareEventsConcurrently(t *testing.T) {
	pool := migrated.NewPool(t)
	w := newWorker(t, pool)
	j := running(t, pool, w, job.TypeJob, time.Now())
	tx, err := pool.Begin(t.Context()) // 其他工作正在讀寫
	must(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(t.Context(), "LOCK TABLE job_events IN ROW EXCLUSIVE MODE")
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	errs := make(chan error)
	other := j
	other.Created = j.Created.AddDate(0, 0, 3)
	for range 5 {
		go func() { errs <- job.PrepareEvents(ctx, pool, other) }()
	}
	for range 5 {
		must(t, <-errs)
	}
}

// 大量的輸出分次讀取，超過一次上限的單一事件也要完整。
func TestLargeStdout(t *testing.T) {
	pool := migrated.NewPool(t)
	w := newWorker(t, pool)
	j := running(t, pool, w, job.TypeJob, time.Now())
	var batch []job.Event
	var want []string
	for i, size := range []int{3 << 20, 3 << 20, 5 << 20, 10, 5 << 20, 5 << 20} {
		e := newEvent(t, int64(i+1), "verbose", "u"+j2s(int64(i)), "", `{}`, nil)
		e.Stdout = strings.Repeat(string(rune('a'+i)), size)
		batch, want = append(batch, e), append(want, e.Stdout+"\n")
	}
	must(t, job.SaveEvents(t.Context(), pool, j, w, batch))
	var got []string
	must(t, job.ReadStdout(t.Context(), pool, j, func(s string) error { got = append(got, s); return nil }))
	if !slices.Equal(got, want) {
		t.Errorf("read %d events, want %d", len(got), len(want))
	}
}

func TestListEventsLimits(t *testing.T) {
	pool := migrated.NewPool(t)
	w := newWorker(t, pool)
	j := running(t, pool, w, job.TypeJob, time.Now())
	long := strings.Repeat("中", 2000) // 6000 位元組
	var batch []job.Event
	for i, name := range []string{"playbook_on_start", "verbose", "playbook_on_play_start", "verbose"} {
		e := newEvent(t, int64(i+1), name, "u"+j2s(int64(i)), "", `{"x": "y"}`, nil)
		e.Stdout = long
		batch = append(batch, e)
	}
	batch[3].Stdout = "short"
	must(t, job.SaveEvents(t.Context(), pool, j, w, batch))
	for name, tt := range map[string]struct {
		opts      job.EventOptions
		full, cut [4]bool // 完整的 stdout、沒有 event_data
	}{
		"preview":       {job.EventOptions{}, [4]bool{true, false, true, true}, [4]bool{}},
		"full":          {job.EventOptions{Full: true}, [4]bool{true, true, true, true}, [4]bool{}},
		"limited":       {job.EventOptions{MaxBytes: 7000}, [4]bool{true, false, false, true}, [4]bool{false, false, true, false}},
		"full, limited": {job.EventOptions{Full: true, MaxBytes: 7000}, [4]bool{true, false, false, true}, [4]bool{false, true, true, false}},
		"nothing fits":  {job.EventOptions{MaxBytes: 1}, [4]bool{false, false, false, true}, [4]bool{true, true, true, true}},
	} {
		q := query.New(job.EventSchema(j.Type))
		q.And(job.EventsOf(j))
		es, err := job.ListEvents(t.Context(), pool, q, tt.opts, -1, 0)
		must(t, err)
		if len(es) != 4 {
			t.Fatalf("%s: events = %d", name, len(es))
		}
		for i, e := range es {
			wantStdout := batch[i].Stdout
			if !tt.full[i] {
				wantStdout = strings.Repeat("中", job.StdoutPreview)
			}
			if e.Counter != int64(i+1) || e.Stdout != wantStdout || e.StdoutCut == tt.full[i] || e.DataOmitted != tt.cut[i] || (string(e.Data) == "{}") != tt.cut[i] {
				t.Errorf("%s: event %d: counter = %d, stdout = %d bytes, cut = %v, omitted = %v, data = %s", name, i, e.Counter, len(e.Stdout), e.StdoutCut, e.DataOmitted, e.Data)
			}
		}
	}
}

// 分割的界線是 UTC 的日期，與工作建立時間的時區無關。
func TestPartitionBoundary(t *testing.T) {
	pool := migrated.NewPool(t)
	w := newWorker(t, pool)
	midnight := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	for _, created := range []time.Time{midnight.Add(-time.Microsecond), midnight, midnight.In(time.FixedZone("", -8*3600))} {
		j := running(t, pool, w, job.TypeJob, created)
		must(t, job.SaveEvents(t.Context(), pool, j, w, []job.Event{newEvent(t, 1, "verbose", "u", "", "{}", nil)}))
		if got := len(events(t, pool, j)); got != 1 {
			t.Errorf("%s: events = %d", created, got)
		}
	}
	if got := partitions(t, pool); got != "job_events_p20261206 job_events_p20261207" {
		t.Errorf("partitions = %s", got)
	}
}
