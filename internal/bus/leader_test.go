package bus

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// candidate 是參加選舉的副本；started、stopped 在開始與結束擔任負責者時收到訊號。
type candidate struct {
	started, stopped chan struct{}
	stop             func()
}

func newCandidate(t *testing.T, pool *pgxpool.Pool, active *atomic.Int32) *candidate {
	c := &candidate{started: make(chan struct{}, 10), stopped: make(chan struct{}, 10)}
	l := &Leader{Pool: pool, Logger: slog.New(slog.DiscardHandler), Interval: 50 * time.Millisecond}
	c.stop = start(t, func(ctx context.Context) {
		l.Run(ctx, func(ctx context.Context) {
			if active.Add(1) != 1 {
				t.Error("two leaders at the same time")
			}
			c.started <- struct{}{}
			<-ctx.Done()
			active.Add(-1)
			c.stopped <- struct{}{}
		})
	})
	return c
}

func wait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting: %s", what)
	}
}

// 同一時間只有一個負責者；它正常結束時由其他副本接手。
func TestLeaderHandover(t *testing.T) {
	pool := newPool(t)
	var active atomic.Int32
	a := newCandidate(t, pool, &active)
	wait(t, a.started, "a leads")
	b := newCandidate(t, pool, &active)
	select {
	case <-b.started:
		t.Fatal("b leads while a is the leader")
	case <-time.After(300 * time.Millisecond):
	}
	a.stop()
	wait(t, a.stopped, "a stops")
	wait(t, b.started, "b takes over")
}

// 負責者的連線中斷時停止工作，之後重新參加選舉。
func TestLeaderConnectionLost(t *testing.T) {
	pool := newPool(t)
	var active atomic.Int32
	c := newCandidate(t, pool, &active)
	wait(t, c.started, "leads")
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(pg_terminate_backend(l.pid)) FROM pg_locks l
		JOIN pg_database d ON d.oid = l.database
		WHERE l.locktype = 'advisory' AND d.datname = current_database()`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("terminated %d connections, %v", n, err)
	}
	wait(t, c.stopped, "stops after losing the connection")
	wait(t, c.started, "leads again")
}
