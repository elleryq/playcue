package bus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	// MaxPayload 是 payload 的上限（位元組），PostgreSQL 要求小於 8000。
	MaxPayload = 7999

	connectTimeout = 10 * time.Second
	defaultIdle    = 30 * time.Second
	pingTimeout    = 5 * time.Second
	minReconnect   = time.Second
	maxReconnect   = 30 * time.Second
	// queueSize 是每個訂閱最多保留的訊息數，超過時改為一個 Resync。
	queueSize = 1024
)

// ErrPayloadTooLarge 表示 payload 超過 MaxPayload。payload 應該只放識別資料。
var ErrPayloadTooLarge = errors.New("notification payload is too large")

// Publish 對 channel 發送通知。q 是交易時，commit 之後才送出，rollback 時不送。
//
// payload 只放識別資料（例如 id），內容由收到的一方從資料庫讀取。含有通知的交易在 commit 時會依序
// 執行，大量寫入時一批只通知一次。
func Publish(ctx context.Context, q db.DBTX, channel, payload string) error {
	if len(payload) > MaxPayload {
		return fmt.Errorf("notify %s: %w (%d bytes)", channel, ErrPayloadTooLarge, len(payload))
	}
	if err := db.New(q).Notify(ctx, db.NotifyParams{Channel: channel, Payload: payload}); err != nil {
		return fmt.Errorf("notify %s: %w", channel, err)
	}
	return nil
}

// Message 是訂閱收到的訊息。
type Message struct {
	Payload string
	// Resync 表示可能遺漏了訊息（剛連線、重新連線或來不及處理），要從資料庫重新讀取。沒有 Payload。
	Resync bool
}

// Bus 以一條專用連線接收所有訂閱的通知。
type Bus struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
	// idle 是沒有收到通知時，確認連線仍然正常的間隔。
	idle time.Duration

	mu      sync.Mutex
	running bool
	subs    map[string][]*Subscription
}

// New 建立 Bus。先以 Subscribe 訂閱，再呼叫 Run。
func New(pool *pgxpool.Pool, logger *slog.Logger) *Bus {
	return &Bus{pool: pool, logger: logger, idle: defaultIdle, subs: map[string][]*Subscription{}}
}

// Subscribe 訂閱 channel。必須在 Run 之前呼叫，否則 panic。
func (b *Bus) Subscribe(channel string) *Subscription {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		panic("bus: Subscribe called after Run")
	}
	s := &Subscription{ready: make(chan struct{}, 1)}
	b.subs[channel] = append(b.subs[channel], s)
	return s
}

// Run 接收通知直到 ctx 取消，斷線時重新連線。沒有任何訂閱時不建立連線。只能呼叫一次。
func (b *Bus) Run(ctx context.Context) {
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	if len(b.subs) == 0 {
		<-ctx.Done()
		return
	}
	delay := minReconnect
	for {
		connected, err := b.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		if connected {
			delay = minReconnect
		}
		b.logger.WarnContext(ctx, "notification connection lost, reconnecting", "error", err, "delay", delay)
		if !sleep(ctx, delay) {
			return
		}
		delay = min(delay*2, maxReconnect)
	}
}

// listen 建立連線、訂閱並分派通知，直到連線中斷。connected 表示曾經訂閱成功。
func (b *Bus) listen(ctx context.Context) (connected bool, err error) {
	conn, err := b.subscribe(ctx)
	if err != nil {
		return false, err
	}
	defer store.CloseConn(ctx, conn)
	// 訂閱之後才要求重新讀取，之後的變更一定會收到通知。
	for _, subs := range b.subs {
		for _, s := range subs {
			s.push(Message{Resync: true})
		}
	}
	for {
		waitCtx, cancel := context.WithTimeout(ctx, b.idle)
		n, err := conn.WaitForNotification(waitCtx)
		cancel()
		switch {
		case n != nil:
			for _, s := range b.subs[n.Channel] {
				s.push(Message{Payload: n.Payload})
			}
		case ctx.Err() != nil:
			return true, ctx.Err()
		case conn.IsClosed():
			return true, err
		default: // 等待逾時，連線仍可使用
			if err := ping(ctx, conn, pingTimeout); err != nil {
				return true, err
			}
		}
	}
}

func (b *Bus) subscribe(ctx context.Context) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	conn, err := store.Connect(ctx, b.pool)
	if err != nil {
		return nil, err
	}
	for channel := range b.subs {
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
			store.CloseConn(ctx, conn)
			return nil, fmt.Errorf("listen %s: %w", channel, err)
		}
	}
	return conn, nil
}

// Subscription 是一個 channel 的訂閱，同一時間只能有一個 goroutine 呼叫 Next。
type Subscription struct {
	ready chan struct{}

	mu    sync.Mutex
	queue []Message
}

// Next 回傳下一個訊息，沒有訊息時等待；ctx 取消時回傳它的錯誤。
// 需要定期檢查的一方以有期限的 ctx 呼叫。
func (s *Subscription) Next(ctx context.Context) (Message, error) {
	for {
		s.mu.Lock()
		if len(s.queue) > 0 {
			m := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			return m, nil
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return Message{}, ctx.Err()
		case <-s.ready:
		}
	}
}

// push 加入訊息，不等待。Resync 或佇列已滿時，之前的訊息都由一個 Resync 取代。
func (s *Subscription) push(m Message) {
	s.mu.Lock()
	if m.Resync || len(s.queue) >= queueSize {
		s.queue = []Message{{Resync: true}}
	} else {
		s.queue = append(s.queue, m)
	}
	s.mu.Unlock()
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

func ping(ctx context.Context, conn *pgx.Conn, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return conn.Ping(ctx)
}

// sleep 等待 d，ctx 取消時回傳 false。
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
