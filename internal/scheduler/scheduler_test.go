package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/bus"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newJob(t *testing.T, pool *pgxpool.Pool, typ job.Type) (id int64) {
	t.Helper()
	must(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		j, err := job.Create(t.Context(), tx, nil, job.Params{Type: typ, Name: "j"})
		if err != nil {
			return err
		}
		id = j.ID
		return job.Start(t.Context(), tx, id)
	}))
	return id
}

// both 是兩個執行節點都連得到。
var both = []string{"a", "b"}

func newWorker(t *testing.T, pool *pgxpool.Pool, name string, nodes []string, age time.Duration) (id int64) {
	t.Helper()
	must(t, pool.QueryRow(t.Context(), `INSERT INTO workers (name, execution_nodes, last_heartbeat)
		VALUES ($1, $2, now() - make_interval(secs => $3)) RETURNING id`, name, nodes, age.Seconds()).Scan(&id))
	return id
}

func get(t *testing.T, pool *pgxpool.Pool, id int64) job.Job {
	t.Helper()
	j, err := job.Get(t.Context(), pool, id)
	must(t, err)
	return j
}

func newScheduler(pool *pgxpool.Pool, limit int64, nodes ...Node) *Scheduler {
	return &Scheduler{
		Conn: pool, Logger: slog.New(slog.DiscardHandler),
		Nodes: func(job.Job) []Node { return nodes },
		Limit: func(context.Context) (int64, error) { return limit, nil },
	}
}

func placement(t *testing.T, pool *pgxpool.Pool, ids []int64) (nodes, workers map[string]int, pending []int64) {
	t.Helper()
	nodes, workers = map[string]int{}, map[string]int{}
	for _, id := range ids {
		if j := get(t, pool, id); j.Status == job.Waiting {
			nodes[j.ExecutionNode]++
			workers[j.ControllerNode]++
		} else {
			pending = append(pending, id)
		}
	}
	return nodes, workers, pending
}

// 依建立的順序指派，受節點與合計的上限限制，平均分給可用的 worker。
func TestSchedule(t *testing.T) {
	pool := migrated.NewPool(t)
	w1 := newWorker(t, pool, "w1", both, 0)
	newWorker(t, pool, "w2", both, 0)
	newWorker(t, pool, "stopping", []string{}, 0)
	newWorker(t, pool, "silent", both, 45*time.Second)
	var ids []int64
	for range 8 {
		ids = append(ids, newJob(t, pool, job.TypeJob))
	}
	s := newScheduler(pool, 6, Node{Name: "a", Capacity: 1}, Node{Name: "b"})
	must(t, s.schedule(t.Context()))
	nodes, workers, pending := placement(t, pool, ids)
	if nodes["a"] != 1 || nodes["b"] != 5 || workers["w1"] != 3 || workers["w2"] != 3 || !slices.Equal(pending, ids[6:]) {
		t.Errorf("nodes = %v, workers = %v, pending = %v", nodes, workers, pending)
	}
	must(t, s.schedule(t.Context()))
	if _, _, pending := placement(t, pool, ids); len(pending) != 2 {
		t.Errorf("pending when full = %v", pending)
	}
	// 降低上限不影響已指派的。
	must(t, newScheduler(pool, 1, Node{Name: "b"}).schedule(t.Context()))
	if _, _, pending := placement(t, pool, ids); len(pending) != 2 {
		t.Errorf("pending after lowering the limit = %v", pending)
	}
	// 失去登記的 worker 的工作退回並重新指派給其他的。
	_, err := pool.Exec(t.Context(), "DELETE FROM workers WHERE id = $1", w1)
	must(t, err)
	must(t, s.schedule(t.Context()))
	if _, workers, _ := placement(t, pool, ids); workers["w1"] != 0 || workers["w2"] != 6 {
		t.Errorf("workers after losing w1 = %v", workers)
	}
}

// 前面的工作因為節點已滿而等待時，不擋住可以在其他節點執行的。
func TestScheduleSkipsBlocked(t *testing.T) {
	pool := migrated.NewPool(t)
	newWorker(t, pool, "w", both, 0)
	first, second, third := newJob(t, pool, job.TypeJob), newJob(t, pool, job.TypeJob), newJob(t, pool, job.TypeAdHocCommand)
	s := newScheduler(pool, 10)
	s.Nodes = func(j job.Job) []Node {
		if j.Type == job.TypeAdHocCommand {
			return []Node{{Name: "b"}}
		}
		return []Node{{Name: "a", Capacity: 1}}
	}
	must(t, s.schedule(t.Context()))
	if a, b, c := get(t, pool, first), get(t, pool, second), get(t, pool, third); a.ExecutionNode != "a" || b.Status != job.Pending || c.ExecutionNode != "b" {
		t.Errorf("jobs = %v %v %v", a.Status, b.Status, c.Status)
	}
}

func TestExplanation(t *testing.T) {
	pool := migrated.NewPool(t)
	old, recent := newJob(t, pool, job.TypeJob), newJob(t, pool, job.TypeJob)
	_, err := pool.Exec(t.Context(), "UPDATE unified_jobs SET created = now() - interval '1 minute' WHERE id = $1", old)
	must(t, err)
	check := func(s *Scheduler, want string) {
		t.Helper()
		must(t, s.schedule(t.Context()))
		if got := get(t, pool, old).Explanation; got != want {
			t.Errorf("explanation = %q, want %q", got, want)
		}
		if got := get(t, pool, recent).Explanation; got != "" {
			t.Errorf("explanation of a recent job = %q", got)
		}
	}
	check(newScheduler(pool, 10, Node{Name: "a"}), NoWorker)
	newWorker(t, pool, "w", both, 0)
	check(newScheduler(pool, 10), NoNode)
	check(newScheduler(pool, 0, Node{Name: "a"}), NoCapacity)
	check(newScheduler(pool, 1, Node{Name: "a"}), "") // 指派後清除
}

// 兩個負責者短暫重疊時不超過上限，也不重複指派。
func TestScheduleConcurrently(t *testing.T) {
	pool := migrated.NewPool(t)
	newWorker(t, pool, "w", both, 0)
	var ids []int64
	for range 20 {
		ids = append(ids, newJob(t, pool, job.TypeJob))
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := newScheduler(pool, 5, Node{Name: "a"}).schedule(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if nodes, _, _ := placement(t, pool, ids); nodes["a"] != 5 {
		t.Errorf("assigned = %v, want 5", nodes)
	}
}

// 收到通知就立即排程，不等定期檢查。
func TestRunWakes(t *testing.T) {
	pool := migrated.NewPool(t)
	newWorker(t, pool, "w", both, 0)
	b := bus.New(pool, slog.New(slog.DiscardHandler))
	s := newScheduler(pool, 1, Node{Name: "a"})
	s.Wake, s.Interval = b.Subscribe(job.ChannelSchedule), time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { b.Run(ctx) })
	wg.Go(func() { s.Run(ctx) })
	defer wg.Wait()
	defer cancel()
	time.Sleep(100 * time.Millisecond)
	id := newJob(t, pool, job.TypeJob)
	for deadline := time.Now().Add(20 * time.Second); get(t, pool, id).Status != job.Waiting; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("job was not assigned")
		}
	}
}

func TestParseNode(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want Node
	}{{"exec", Node{Name: "exec"}}, {" exec = 5 ", Node{Name: "exec", Capacity: 5}}} {
		if got, err := ParseNode(tt.in); err != nil || got != tt.want {
			t.Errorf("ParseNode(%q) = %+v, %v", tt.in, got, err)
		}
	}
	for _, in := range []string{"", "=5", "exec=", "exec=0", "exec=-1", "exec=x"} {
		if _, err := ParseNode(in); err == nil {
			t.Errorf("ParseNode(%q) succeeded", in)
		}
	}
}

// 只指派到有 worker 連得到的執行節點，由連得到的 worker 控制；各工作說明自己等待的原因。
func TestScheduleReachable(t *testing.T) {
	pool := migrated.NewPool(t)
	w1 := newWorker(t, pool, "w1", []string{"b"}, 0)
	newWorker(t, pool, "w2", []string{}, 0)
	ids := []int64{newJob(t, pool, job.TypeJob), newJob(t, pool, job.TypeJob), newJob(t, pool, job.TypeJob)}
	command, update := newJob(t, pool, job.TypeAdHocCommand), newJob(t, pool, job.TypeProjectUpdate)
	_, err := pool.Exec(t.Context(), "UPDATE unified_jobs SET created = now() - interval '1 minute'")
	must(t, err)
	s := newScheduler(pool, 10)
	s.Nodes = func(j job.Job) []Node {
		switch j.Type {
		case job.TypeAdHocCommand:
			return []Node{{Name: "a"}}
		case job.TypeProjectUpdate:
			return nil
		default:
			return []Node{{Name: "a"}, {Name: "b", Capacity: 2}}
		}
	}
	must(t, s.schedule(t.Context()))
	nodes, workers, pending := placement(t, pool, ids)
	if nodes["b"] != 2 || workers["w1"] != 2 || !slices.Equal(pending, ids[2:]) {
		t.Errorf("nodes = %v, workers = %v, pending = %v", nodes, workers, pending)
	}
	for id, want := range map[int64]string{ids[2]: NoCapacity, command: NoWorker, update: NoNode} {
		if got := get(t, pool, id).Explanation; got != want {
			t.Errorf("explanation of job %d = %q, want %q", id, got, want)
		}
	}
	// 連上另一個節點之後指派其他的。
	_, err = pool.Exec(t.Context(), "UPDATE workers SET execution_nodes = '{a,b}' WHERE id = $1", w1)
	must(t, err)
	must(t, s.schedule(t.Context()))
	if a, b := get(t, pool, ids[2]), get(t, pool, command); a.ExecutionNode != "a" || b.ExecutionNode != "a" {
		t.Errorf("execution nodes = %q, %q", a.ExecutionNode, b.ExecutionNode)
	}
}

// 等待相依的工作結束才指派；相依的工作沒有成功時標為失敗。同一個 project 的 update 依序執行。
func TestDependencies(t *testing.T) {
	pool := migrated.NewPool(t)
	newWorker(t, pool, "w", both, 0)
	s := newScheduler(pool, 10, Node{Name: "a"})
	depend := func(id, on int64) {
		t.Helper()
		must(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error { return job.DependOn(t.Context(), tx, id, on) }))
	}
	set := func(id int64, status job.Status) {
		t.Helper()
		_, err := pool.Exec(t.Context(), "UPDATE unified_jobs SET status = $2, finished = now(), worker_id = NULL WHERE id = $1", id, status)
		must(t, err)
	}
	check := func(id int64, want job.Status) job.Job {
		t.Helper()
		j := get(t, pool, id)
		if j.Status != want {
			t.Errorf("job %d = %s, want %s", id, j.Status, want)
		}
		return j
	}

	good, bad := newJob(t, pool, job.TypeProjectUpdate), newJob(t, pool, job.TypeProjectUpdate)
	afterGood, afterBad := newJob(t, pool, job.TypeJob), newJob(t, pool, job.TypeJob)
	chained := newJob(t, pool, job.TypeJob)
	depend(afterGood, good)
	depend(afterBad, good)
	depend(afterBad, bad)
	depend(chained, afterBad)
	_, err := pool.Exec(t.Context(), "UPDATE unified_jobs SET created = now() - interval '1 minute' WHERE id = $1", afterGood)
	must(t, err)
	must(t, s.schedule(t.Context()))
	check(good, job.Waiting)
	if j := check(afterGood, job.Pending); j.Explanation != fmt.Sprintf("waiting for projectupdate-%d to finish", good) {
		t.Errorf("explanation = %q", j.Explanation)
	}
	set(good, job.Successful)
	set(bad, job.Canceled)
	must(t, s.schedule(t.Context()))
	if j := check(afterGood, job.Waiting); j.Explanation != "" {
		t.Errorf("explanation after scheduling = %q", j.Explanation)
	}
	want := fmt.Sprintf(`Previous Task Failed: {"job_type": "project_update", "job_name": "j", "job_id": "%d"}`, bad)
	if j := check(afterBad, job.Failed); j.Explanation != want {
		t.Errorf("explanation = %q, want %q", j.Explanation, want)
	}
	check(chained, job.Failed)

	// 刪除失敗的工作時，等待它的不能因此執行。
	failed, waiter := newJob(t, pool, job.TypeProjectUpdate), newJob(t, pool, job.TypeJob)
	depend(waiter, failed)
	set(failed, job.Failed)
	must(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		j, err := job.Lock(t.Context(), tx, failed)
		if err != nil {
			return err
		}
		return job.Delete(t.Context(), tx, j)
	}))
	must(t, s.schedule(t.Context()))
	check(waiter, job.Failed)

	var project int64
	must(t, pool.QueryRow(t.Context(), `WITH o AS (INSERT INTO organizations (name) VALUES ('o') RETURNING id)
		INSERT INTO projects (name, organization_id, scm_url) SELECT 'p', id, 'u' FROM o RETURNING id`).Scan(&project))
	first, second := newJob(t, pool, job.TypeProjectUpdate), newJob(t, pool, job.TypeProjectUpdate)
	_, err = pool.Exec(t.Context(), `INSERT INTO project_updates (id, project_id, scm_type, scm_url, scm_branch, scm_refspec, scm_clean, scm_delete_on_update, timeout)
		SELECT unnest($1::bigint[]), $2, 'git', '', '', '', false, false, 0`, []int64{first, second}, project)
	must(t, err)
	must(t, s.schedule(t.Context()))
	check(first, job.Waiting)
	check(second, job.Pending)
	set(first, job.Failed) // 不影響下一個
	must(t, s.schedule(t.Context()))
	check(second, job.Waiting)
}
