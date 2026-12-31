package job_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

func inTx(t *testing.T, pool *pgxpool.Pool, f func(ctx context.Context, tx pgx.Tx) error) error {
	t.Helper()
	return pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error { return f(t.Context(), tx) })
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func create(t *testing.T, pool *pgxpool.Pool) job.Job {
	t.Helper()
	var j job.Job
	must(t, inTx(t, pool, func(ctx context.Context, tx pgx.Tx) (err error) {
		j, err = job.Create(ctx, tx, nil, job.Params{Type: job.TypeJob, Name: "demo", LaunchType: "manual"})
		return err
	}))
	return j
}

func start(t *testing.T, pool *pgxpool.Pool, id int64) error {
	t.Helper()
	return inTx(t, pool, func(ctx context.Context, tx pgx.Tx) error { return job.Start(ctx, tx, id) })
}

func newWorker(t *testing.T, pool *pgxpool.Pool) (id int64) {
	t.Helper()
	must(t, pool.QueryRow(t.Context(), "INSERT INTO workers (name) VALUES ('w') RETURNING id").Scan(&id))
	return id
}

func assign(t *testing.T, pool *pgxpool.Pool, id, worker int64) {
	t.Helper()
	must(t, inTx(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		return job.Assign(ctx, tx, job.Job{ID: id}, "exec", worker, "w")
	}))
}

// waiting 建立並指派一個工作。
func waiting(t *testing.T, pool *pgxpool.Pool, worker int64) int64 {
	t.Helper()
	j := create(t, pool)
	must(t, start(t, pool, j.ID))
	assign(t, pool, j.ID, worker)
	return j.ID
}

func get(t *testing.T, pool *pgxpool.Pool, id int64) job.Job {
	t.Helper()
	j, err := job.Get(t.Context(), pool, id)
	must(t, err)
	return j
}

func cancel(t *testing.T, pool *pgxpool.Pool, id int64) (j job.Job, err error) {
	t.Helper()
	err = inTx(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		j, err = job.Cancel(ctx, tx, id)
		return err
	})
	return j, err
}

func units(t *testing.T, pool *pgxpool.Pool) (n int) {
	t.Helper()
	must(t, pool.QueryRow(t.Context(), "SELECT count(*) FROM work_units").Scan(&n))
	return n
}

func TestLifecycle(t *testing.T) {
	pool := migrated.NewPool(t)
	ctx := t.Context()
	w := newWorker(t, pool)
	j := create(t, pool)
	if j.Status != job.New || j.Failed || j.Elapsed != 0 || string(j.Env) != "{}" {
		t.Errorf("new job = %+v", j)
	}
	must(t, start(t, pool, j.ID))
	if err := start(t, pool, j.ID); !errors.Is(err, job.ErrState) {
		t.Errorf("second start = %v, want ErrState", err)
	}
	assign(t, pool, j.ID, w)
	if _, err := job.Claim(ctx, pool, j.ID, w+1, "u0"); !errors.Is(err, job.ErrState) {
		t.Errorf("claim by another worker = %v, want ErrState", err)
	}
	got, err := job.Claim(ctx, pool, j.ID, w, "u1")
	must(t, err)
	if got.Status != job.Running || got.Started == nil || got.WorkUnitID != "u1" || got.ExecutionNode != "exec" || got.ControllerNode != "w" {
		t.Errorf("running job = %+v", got)
	}
	if _, err := job.Claim(ctx, pool, j.ID, w, "u2"); !errors.Is(err, job.ErrState) {
		t.Errorf("second claim = %v, want ErrState", err)
	}
	if n := units(t, pool); n != 1 {
		t.Errorf("work units = %d, want 1", n)
	}
	// 執行端的內容可能含有資料庫不接受的字元。
	must(t, job.SetRuntime(ctx, pool, j.ID, w, job.Runtime{Args: []string{"a", "b\x00"}, Cwd: "/r\x00", Env: map[string]string{"A": "\xff\x00"}}))
	must(t, job.Finish(ctx, pool, j.ID, w, job.Outcome{Status: job.Failed, Explanation: "why\x00", Traceback: "tb"}, nil))
	got = get(t, pool, j.ID)
	var env map[string]string
	must(t, json.Unmarshal(got.Env, &env))
	if got.Status != job.Failed || !got.Failed || got.Finished == nil || got.WorkerID != nil || got.Explanation != "why" ||
		got.ResultTraceback != "tb" || got.Cwd != "/r" || env["A"] != "\uFFFD" {
		t.Errorf("finished job = %+v", got)
	}
	if err := job.Finish(ctx, pool, j.ID, w, job.Outcome{Status: job.Successful}, nil); !errors.Is(err, job.ErrState) {
		t.Errorf("second finish = %v, want ErrState", err)
	}
	if _, err := job.Get(ctx, pool, j.ID+1); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("missing job = %v, want ErrNotFound", err)
	}
}

func TestCancel(t *testing.T) {
	pool := migrated.NewPool(t)
	w := newWorker(t, pool)
	unstarted := create(t, pool)
	pending := create(t, pool)
	must(t, start(t, pool, pending.ID))
	assigned := waiting(t, pool, w)
	for _, id := range []int64{unstarted.ID, pending.ID, assigned} {
		j, err := cancel(t, pool, id)
		if err != nil || j.Status != job.Canceled || !j.Failed || !j.CancelFlag || j.CanceledOn == nil || j.Finished == nil {
			t.Errorf("cancel unstarted = %+v, %v", j, err)
		}
	}
	if _, err := job.Claim(t.Context(), pool, assigned, w, "u"); !errors.Is(err, job.ErrState) {
		t.Errorf("claim canceled job = %v, want ErrState", err)
	}
	if _, err := cancel(t, pool, assigned); !errors.Is(err, job.ErrState) {
		t.Errorf("cancel finished job = %v, want ErrState", err)
	}

	// 執行中的工作只記下要求。
	running := waiting(t, pool, w)
	_, err := job.Claim(t.Context(), pool, running, w, "u")
	must(t, err)
	first, err := cancel(t, pool, running)
	if err != nil || first.Status != job.Running || !first.CancelFlag || first.CanceledOn == nil {
		t.Errorf("cancel running = %+v, %v", first, err)
	}
	second, err := cancel(t, pool, running)
	if err != nil || !second.CanceledOn.Equal(*first.CanceledOn) {
		t.Errorf("second cancel = %+v, %v", second, err)
	}
}

func TestLost(t *testing.T) {
	pool := migrated.NewPool(t)
	w1, w2 := newWorker(t, pool), newWorker(t, pool)
	wait1, run1, run2 := waiting(t, pool, w1), waiting(t, pool, w1), waiting(t, pool, w2)
	for id, w := range map[int64]int64{run1: w1, run2: w2} {
		_, err := job.Claim(t.Context(), pool, id, w, executorID(id))
		must(t, err)
	}
	lost := func(id int64) (returned, failed []int64) {
		t.Helper()
		must(t, inTx(t, pool, func(ctx context.Context, tx pgx.Tx) (err error) {
			returned, failed, err = job.Lost(ctx, tx, id)
			return err
		}))
		return returned, failed
	}
	if r, f := lost(0); len(r)+len(f) != 0 {
		t.Errorf("lost with all workers registered = %v, %v", r, f)
	}
	if r, f := lost(w1); len(r) != 1 || r[0] != wait1 || len(f) != 1 || f[0] != run1 {
		t.Errorf("lost = %v, %v", r, f)
	}
	if j := get(t, pool, wait1); j.Status != job.Pending || j.ExecutionNode != "" || j.ControllerNode != "" {
		t.Errorf("waiting job = %+v", j)
	}
	if j := get(t, pool, run1); j.Status != job.Failed || j.Explanation != job.LostExplanation {
		t.Errorf("running job = %+v", j)
	}
	if err := job.Finish(t.Context(), pool, run1, w1, job.Outcome{Status: job.Successful}, nil); !errors.Is(err, job.ErrState) {
		t.Errorf("finish by lost worker = %v, want ErrState", err)
	}
	// 登記已經不在的也要處理。
	_, err := pool.Exec(t.Context(), "DELETE FROM workers WHERE id = $1", w2)
	must(t, err)
	if _, f := lost(0); len(f) != 1 || f[0] != run2 {
		t.Errorf("lost without registration = %v", f)
	}
}

func executorID(id int64) string { return "u" + string(rune('0'+id%10)) }

func TestCreateUnknownActor(t *testing.T) {
	pool := migrated.NewPool(t)
	err := inTx(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := job.Create(ctx, tx, new(int64(999)), job.Params{Type: job.TypeJob, Name: "x"})
		return err
	})
	if !errors.Is(err, core.ErrUnknownActor) {
		t.Errorf("err = %v, want ErrUnknownActor", err)
	}
}
