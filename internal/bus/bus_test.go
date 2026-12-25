package bus

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

const testTimeout = 20 * time.Second

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := store.Open(t.Context(), storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// start 在背景執行 run，測試結束時（關閉連線池之前）停止並等待。
func start(t *testing.T, run func(context.Context)) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { run(ctx) })
	stop = func() { cancel(); wg.Wait() }
	t.Cleanup(stop)
	return stop
}

func next(t *testing.T, s *Subscription) Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	m, err := s.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return m
}

func publish(t *testing.T, pool *pgxpool.Pool, channel, payload string) {
	t.Helper()
	if err := Publish(t.Context(), pool, channel, payload); err != nil {
		t.Fatal(err)
	}
}

func TestPublishSubscribe(t *testing.T) {
	pool := newPool(t)
	b := New(pool, slog.New(slog.DiscardHandler))
	jobs, jobs2, other := b.Subscribe("Jobs"), b.Subscribe("Jobs"), b.Subscribe("other")
	start(t, b.Run)
	for _, s := range []*Subscription{jobs, jobs2, other} {
		if m := next(t, s); !m.Resync {
			t.Fatalf("first message = %+v, want resync", m)
		}
	}

	// rollback 的通知不會送出，commit 之後才送出。
	for _, commit := range []bool{false, true} {
		tx, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		payload := "rolled back"
		if commit {
			payload = "committed"
		}
		if err := Publish(t.Context(), tx, "Jobs", payload); err != nil {
			t.Fatal(err)
		}
		if commit {
			err = tx.Commit(t.Context())
		} else {
			err = tx.Rollback(t.Context())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	largest := strings.Repeat("x", MaxPayload)
	publish(t, pool, "other", largest)
	for _, s := range []*Subscription{jobs, jobs2} {
		if m := next(t, s); m.Payload != "committed" || m.Resync {
			t.Errorf("message = %+v", m)
		}
	}
	if m := next(t, other); m.Payload != largest {
		t.Errorf("payload length = %d, want %d", len(m.Payload), MaxPayload)
	}
	if err := Publish(t.Context(), pool, "other", largest+"x"); !errors.Is(err, ErrPayloadTooLarge) {
		t.Errorf("err = %v, want ErrPayloadTooLarge", err)
	}
}

// 連線中斷後重新連線、重新訂閱，並要求重新讀取。
func TestReconnect(t *testing.T) {
	pool := newPool(t)
	b := New(pool, slog.New(slog.DiscardHandler))
	s := b.Subscribe("jobs")
	start(t, b.Run)
	next(t, s)
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
		WHERE datname = current_database() AND query LIKE 'LISTEN%'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("terminated %d connections, %v", n, err)
	}
	if m := next(t, s); !m.Resync {
		t.Errorf("message after reconnect = %+v, want resync", m)
	}
	publish(t, pool, "jobs", "1")
	if m := next(t, s); m.Payload != "1" {
		t.Errorf("message = %+v", m)
	}
}

// 沒有通知時確認連線後繼續等待，不重新連線，之後的通知照常收到。
func TestIdleConnection(t *testing.T) {
	pool := newPool(t)
	b := New(pool, slog.New(slog.DiscardHandler))
	b.idle = 20 * time.Millisecond
	s := b.Subscribe("jobs")
	start(t, b.Run)
	next(t, s)
	for _, payload := range []string{"1", "2", "3"} {
		time.Sleep(5 * b.idle)
		publish(t, pool, "jobs", payload)
		if m := next(t, s); m.Payload != payload || m.Resync {
			t.Errorf("message = %+v, want %s without resync", m, payload)
		}
	}
}

func TestSubscriptionOverflow(t *testing.T) {
	s := &Subscription{ready: make(chan struct{}, 1)}
	for range queueSize + 1 {
		s.push(Message{Payload: "old"})
	}
	s.push(Message{Payload: "new"})
	if m := next(t, s); !m.Resync {
		t.Errorf("message = %+v, want resync", m)
	}
	if m := next(t, s); m.Payload != "new" {
		t.Errorf("message = %+v, want new", m)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestRunWithoutSubscriptions(t *testing.T) {
	b := New(nil, slog.New(slog.DiscardHandler)) // 沒有訂閱時不使用連線池
	start(t, b.Run)()
	defer func() {
		if recover() == nil {
			t.Error("Subscribe after Run did not panic")
		}
	}()
	b.Subscribe("late")
}
