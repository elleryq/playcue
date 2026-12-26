package scheduler

import (
	"context"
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

func newWorker(t *testing.T, pool *pgxpool.Pool, name string, accepts bool, age time.Duration) (id int64) {
	t.Helper()
	must(t, pool.QueryRow(t.Context(), `INSERT INTO workers (name, accepts_jobs, last_heartbeat)
		VALUES ($1, $2, now() - make_interval(secs => $3)) RETURNING id`, name, accepts, age.Seconds()).Scan(&id))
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
	w1 := newWorker(t, pool, "w1", true, 0)
	newWorker(t, pool, "w2", true, 0)
	newWorker(t, pool, "stopping", false, 0)
	newWorker(t, pool, "silent", true, 45*time.Second)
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
	newWorker(t, pool, "w", true, 0)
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
	newWorker(t, pool, "w", true, 0)
	check(newScheduler(pool, 10), NoNode)
	check(newScheduler(pool, 0, Node{Name: "a"}), NoCapacity)
	check(newScheduler(pool, 1, Node{Name: "a"}), "") // 指派後清除
}

// 兩個負責者短暫重疊時不超過上限，也不重複指派。
func TestScheduleConcurrently(t *testing.T) {
	pool := migrated.NewPool(t)
	newWorker(t, pool, "w", true, 0)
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
	newWorker(t, pool, "w", true, 0)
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
