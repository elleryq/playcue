package audit

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	// cleanupLockID 是清理時取得的 advisory lock，不可與 store 的 migration 相同。
	cleanupLockID int64 = 0x706c61796163 // "playac"
	// cleanupBatch 是每個交易刪除的筆數，避免一次刪除大量資料而長時間占用資源。
	cleanupBatch = 1000
)

// Cleaner 刪除超過保留天數的紀錄。
type Cleaner struct {
	Conn store.Conn
	// Retention 回傳保留天數（設定 ACTIVITY_STREAM_RETENTION_DAYS），0 表示永久保留。回傳錯誤時不刪除。
	Retention func(ctx context.Context) (int64, error)
	Logger    *slog.Logger
}

// Run 每隔 interval 清理一次，直到 ctx 取消（由 worker 角色執行）。失敗只記錄，下一輪再試。
func (c *Cleaner) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		n, err := c.Clean(ctx)
		if err != nil && ctx.Err() == nil {
			c.Logger.ErrorContext(ctx, "delete old activity stream entries", "error", err)
		}
		if n > 0 {
			c.Logger.InfoContext(ctx, "deleted old activity stream entries", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Clean 分批刪除超過保留天數的紀錄，回傳刪除的筆數。其他副本正在清理時停止，由它繼續。
func (c *Cleaner) Clean(ctx context.Context) (int64, error) {
	days, err := c.Retention(ctx)
	if err != nil {
		return 0, fmt.Errorf("get retention: %w", err)
	}
	if days <= 0 {
		return 0, nil
	}
	var total int64
	for {
		n, err := c.batch(ctx, days)
		total += n
		if err != nil || n < cleanupBatch {
			return total, err
		}
	}
}

func (c *Cleaner) batch(ctx context.Context, days int64) (n int64, err error) {
	err = pgx.BeginFunc(ctx, c.Conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		ok, err := q.TryLockActivityCleanup(ctx, cleanupLockID)
		if err != nil || !ok {
			return err
		}
		n, err = q.DeleteOldActivity(ctx, db.DeleteOldActivityParams{Days: int32(days), Batch: cleanupBatch}) //nolint:gosec // 設定的上限在 int32 的範圍內
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
