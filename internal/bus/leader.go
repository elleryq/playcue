package bus

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	// leaderLockID 是負責者持有的 advisory lock，不可與 store 的 migration 相同。
	leaderLockID int64 = 0x706c61796c64 // "playld"
	// leaderInterval 是嘗試成為負責者，以及負責者確認連線的間隔。
	leaderInterval = 5 * time.Second
)

// Leader 從多個副本中選出一個負責者（ADR 0042）。
type Leader struct {
	Pool   *pgxpool.Pool
	Logger *slog.Logger
	// Interval 是嘗試取得鎖與確認連線的間隔，0 時為 5 秒。
	Interval time.Duration
}

// Run 參加選舉直到 ctx 取消，成為負責者時執行 lead；回傳前會等 lead 結束並釋放鎖。
//
// 失去負責者身分時取消 lead 的 ctx，等它回傳後重新參加選舉，所以 lead 可能執行多次，也必須在 ctx
// 取消後儘快回傳。連線中斷時可能短暫有兩個負責者，lead 的寫入不可只依賴自己是負責者。
func (l *Leader) Run(ctx context.Context, lead func(ctx context.Context)) {
	interval := cmp.Or(l.Interval, leaderInterval)
	for {
		if err := l.term(ctx, interval, lead); err != nil && ctx.Err() == nil {
			l.Logger.WarnContext(ctx, "leader election interrupted, retrying", "error", err, "delay", interval)
		}
		if !sleep(ctx, interval) {
			return
		}
	}
}

// term 等到成為負責者並執行 lead，直到 lead 結束、連線中斷或 ctx 取消。關閉連線就會釋放鎖。
func (l *Leader) term(ctx context.Context, interval time.Duration, lead func(ctx context.Context)) error {
	conn, err := l.connect(ctx)
	if err != nil {
		return err
	}
	defer store.CloseConn(ctx, conn)
	for {
		ok, err := tryLock(ctx, conn)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		if !sleep(ctx, interval) {
			return ctx.Err()
		}
	}

	l.Logger.InfoContext(ctx, "became leader")
	defer l.Logger.InfoContext(ctx, "stopped being leader")
	leadCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		lead(leadCtx)
	}()
	// 先等 lead 結束才關閉連線（後註冊的 defer 先執行）。
	defer func() {
		cancel()
		<-done
	}()

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := ping(ctx, conn, pingTimeout); err != nil {
				return fmt.Errorf("check leader connection: %w", err)
			}
		}
	}
}

func (l *Leader) connect(ctx context.Context) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	return store.Connect(ctx, l.Pool)
}

func tryLock(ctx context.Context, conn *pgx.Conn) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	ok, err := db.New(conn).TryAdvisoryLock(ctx, leaderLockID)
	if err != nil {
		return false, fmt.Errorf("acquire leader lock: %w", err)
	}
	return ok, nil
}
