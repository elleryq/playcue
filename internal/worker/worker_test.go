package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

const testTimeout = 20 * time.Second

func start(t *testing.T, w *Worker) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { w.Run(ctx) })
	stop = func() { cancel(); wg.Wait() }
	t.Cleanup(stop)
	return stop
}

func receive(t *testing.T, ch <-chan int64, what string) int64 {
	t.Helper()
	select {
	case id := <-ch:
		return id
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting: %s", what)
		return 0
	}
}

func count(t *testing.T, pool *pgxpool.Pool) (n int) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM workers").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// expire 讓 worker 的心跳過期。
func expire(t *testing.T, pool *pgxpool.Pool, id int64) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "UPDATE workers SET last_heartbeat = now() - interval '61 seconds' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
}

func fresh(t *testing.T, pool *pgxpool.Pool, id int64) (ok bool) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), "SELECT last_heartbeat > now() - interval '30 seconds' FROM workers WHERE id = $1", id).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func waitFresh(t *testing.T, pool *pgxpool.Pool, id int64) {
	t.Helper()
	for deadline := time.Now().Add(testTimeout); !fresh(t, pool, id); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("heartbeat was not updated")
		}
	}
}

func TestWorkerLifecycle(t *testing.T) {
	pool := migrated.NewPool(t)
	started, stopping := make(chan int64, 10), make(chan int64, 10)
	release := make(chan struct{})
	w := &Worker{
		Conn: pool, Logger: slog.New(slog.DiscardHandler), Name: "w1", Interval: 50 * time.Millisecond,
		Session: func(ctx context.Context, id int64) {
			started <- id
			<-ctx.Done()
			stopping <- id
			<-release
		},
	}
	stop := start(t, w)
	id := receive(t, started, "session starts")
	expire(t, pool, id)
	waitFresh(t, pool, id)

	// 被判定失聯：停止原本的工作，以新的 id 重新登記。
	if _, err := pool.Exec(t.Context(), "DELETE FROM workers WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, stopping, "session stops after being lost"); got != id {
		t.Errorf("stopped session = %d, want %d", got, id)
	}
	release <- struct{}{}
	id2 := receive(t, started, "session restarts")
	if id2 == id {
		t.Errorf("registration id %d was reused", id)
	}

	// 停止時，Session 結束之前仍更新心跳；結束後刪除登記。
	stopped := make(chan struct{})
	go func() { defer close(stopped); stop() }()
	receive(t, stopping, "session stops on shutdown")
	expire(t, pool, id2)
	waitFresh(t, pool, id2)
	close(release)
	select {
	case <-stopped:
	case <-time.After(testTimeout):
		t.Fatal("Run did not return")
	}
	if n := count(t, pool); n != 0 {
		t.Errorf("workers after shutdown = %d, want 0", n)
	}
}

func TestReap(t *testing.T) {
	pool := migrated.NewPool(t)
	ctx := t.Context()
	ids := map[string]int64{}
	for _, name := range []string{"alive", "bad", "lost"} {
		var id int64
		if err := pool.QueryRow(ctx, "INSERT INTO workers (name) VALUES ($1) RETURNING id", name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[name] = id
	}
	expire(t, pool, ids["bad"])
	expire(t, pool, ids["lost"])

	// OnLost 的寫入與刪除登記在同一個交易；其中一個失敗時 rollback，不影響其他的。
	errBad := errors.New("bad")
	fail := true
	var handled []string
	r := &Reaper{Conn: pool, Logger: slog.New(slog.DiscardHandler), OnLost: func(ctx context.Context, tx pgx.Tx, w Lost) error {
		if w.ID != ids[w.Name] || w.LastHeartbeat.IsZero() {
			t.Errorf("lost worker = %+v", w)
		}
		if _, err := tx.Exec(ctx, "UPDATE workers SET name = name || '!' WHERE id = $1", ids["alive"]); err != nil {
			return err
		}
		if w.Name == "bad" && fail {
			return errBad
		}
		handled = append(handled, w.Name)
		return nil
	}}
	reap := func() error { return r.reapBefore(ctx, time.Now().Add(-30*time.Second)) }
	if err := reap(); !errors.Is(err, errBad) {
		t.Errorf("reap err = %v, want %v", err, errBad)
	}
	if len(handled) != 1 || handled[0] != "lost" || count(t, pool) != 2 {
		t.Errorf("handled = %v, workers = %d", handled, count(t, pool))
	}
	fail = false
	if err := reap(); err != nil {
		t.Error(err)
	}
	if err := reap(); err != nil {
		t.Error(err)
	}
	var name string
	if err := pool.QueryRow(ctx, "SELECT name FROM workers").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "alive!!" {
		t.Errorf("remaining worker = %q, want alive!! (one update per handled worker)", name)
	}
}

// 剛成為負責者時不立即判定失聯。
func TestReaperWaitsFirst(t *testing.T) {
	pool := migrated.NewPool(t)
	var id int64
	if err := pool.QueryRow(t.Context(), "INSERT INTO workers (name) VALUES ('w') RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}
	expire(t, pool, id)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	(&Reaper{Conn: pool, Logger: slog.New(slog.DiscardHandler), Interval: time.Millisecond}).Run(ctx)
	if n := count(t, pool); n != 1 {
		t.Errorf("workers = %d, want 1", n)
	}
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

// failWrites 讓資料表的寫入失敗，回傳恢復的函式。
func failWrites(t *testing.T, pool *pgxpool.Pool, table string) (restore func()) {
	t.Helper()
	exec(t, pool, `CREATE OR REPLACE FUNCTION fail_write() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'write failed'; END $$`)
	exec(t, pool, "CREATE TRIGGER fail_write BEFORE INSERT OR UPDATE ON "+table+" FOR EACH ROW EXECUTE FUNCTION fail_write()")
	return func() {
		t.Helper()
		exec(t, pool, "DROP TRIGGER fail_write ON "+table)
	}
}

// 暫時無法更新心跳時不中斷 Session，恢復後沿用原本的登記。
func TestHeartbeatRecovers(t *testing.T) {
	pool := migrated.NewPool(t)
	started, stopping := make(chan int64, 10), make(chan int64, 10)
	start(t, &Worker{
		Conn: pool, Logger: slog.New(slog.DiscardHandler), Name: "w1", Interval: 50 * time.Millisecond,
		Session: func(ctx context.Context, id int64) {
			started <- id
			<-ctx.Done()
			stopping <- id
		},
	})
	id := receive(t, started, "session starts")
	expire(t, pool, id)
	restore := failWrites(t, pool, "workers")
	time.Sleep(300 * time.Millisecond) // 數次更新失敗
	restore()
	waitFresh(t, pool, id)
	select {
	case <-stopping:
		t.Error("session was interrupted")
	case <-started:
		t.Error("worker registered again")
	default:
	}
}

// 資料庫無法寫入之後，重新等待 Timeout 才判定失聯。
func TestReaperWaitsAfterWriteFailure(t *testing.T) {
	pool := migrated.NewPool(t)
	var id int64
	if err := pool.QueryRow(t.Context(), "INSERT INTO workers (name, last_heartbeat) VALUES ('w', now() + interval '1 hour') RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}
	const timeout = time.Second
	r := &Reaper{Conn: pool, Logger: slog.New(slog.DiscardHandler), Interval: 20 * time.Millisecond, Timeout: timeout}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { r.Run(ctx) })
	defer wg.Wait()
	defer cancel()
	time.Sleep(timeout * 3 / 2) // 開始時的等待已結束

	restore := failWrites(t, pool, "worker_checks")
	time.Sleep(timeout / 5)
	expire(t, pool, id)
	restore()
	time.Sleep(timeout / 2)
	if n := count(t, pool); n != 1 {
		t.Fatal("worker was removed right after writes recovered")
	}
	for deadline := time.Now().Add(testTimeout); count(t, pool) != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("lost worker was not removed")
		}
	}
}

func TestGrace(t *testing.T) {
	g := grace{timeout: time.Minute}
	local, dbTime := time.Unix(1000, 0), time.Unix(5000, 0)
	for i, step := range []struct {
		local, db time.Duration // 與上一步的時間差
		err       error
		want      bool
	}{
		{0, 0, nil, false}, // 剛開始
		{30 * time.Second, 30 * time.Second, nil, false},
		{30 * time.Second, 30 * time.Second, nil, true},
		{10 * time.Second, 10 * time.Second, nil, true},
		{10 * time.Second, 10 * time.Second, errors.New("read-only"), false}, // 無法寫入
		{10 * time.Second, 10 * time.Second, nil, false},
		{20 * time.Second, 20 * time.Second, nil, false},
		{30 * time.Second, 30 * time.Second, nil, true},
		{10 * time.Second, 2 * time.Minute, nil, false}, // 時鐘往前跳
		{30 * time.Second, 30 * time.Second, nil, false},
		{30 * time.Second, 30 * time.Second, nil, true},
		{10 * time.Second, -time.Hour, nil, false}, // 時鐘往回跳
	} {
		local, dbTime = local.Add(step.local), dbTime.Add(step.db)
		if got := g.ready(dbTime, step.err, local); got != step.want {
			t.Errorf("step %d: ready = %v, want %v", i, got, step.want)
		}
	}
}
