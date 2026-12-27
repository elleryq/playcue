package jobcontrol

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	// DefaultSweepInterval 是檢查的間隔。
	DefaultSweepInterval = time.Minute
	// sweepTimeout 是清除一個工作的時間上限。執行節點要等 ansible-runner 停止才回應。
	sweepTimeout = time.Minute
)

// Sweeper 清除沒有 worker 控制的工作：worker 失效時還在執行節點上執行的，以及沒有確認釋放的（ADR 0048）。
type Sweeper struct {
	Conn   store.Conn
	Logger *slog.Logger
	// Release 停止並釋放執行節點 node 上的工作，工作已不存在時也要回傳 nil。
	Release func(ctx context.Context, node, unitID string) error
	// Interval 為 0 時使用 DefaultSweepInterval。
	Interval time.Duration
}

// Run 定期清除，直到 ctx 取消。
func (s *Sweeper) Run(ctx context.Context) {
	for {
		if err := s.sweep(ctx); err != nil && ctx.Err() == nil {
			s.Logger.ErrorContext(ctx, "clean up abandoned work", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cmp.Or(s.Interval, DefaultSweepInterval)):
		}
	}
}

// sweep 各執行節點同時處理，連不上的節點不影響其他節點。同一個節點依序處理，失敗時這一輪不再試其他的。
func (s *Sweeper) sweep(ctx context.Context) error {
	units, err := db.New(s.Conn).ListAbandonedWorkUnits(ctx)
	if err != nil {
		return fmt.Errorf("list abandoned work units: %w", err)
	}
	nodes := map[string][]db.ListAbandonedWorkUnitsRow{}
	for _, u := range units {
		nodes[u.ExecutionNode] = append(nodes[u.ExecutionNode], u)
	}
	var wg sync.WaitGroup
	for node, units := range nodes {
		// 其中一個一直失敗時，不會每次都擋住相同的其他工作。
		rand.Shuffle(len(units), func(i, j int) { units[i], units[j] = units[j], units[i] }) //nolint:gosec // G404：只用來改變順序
		wg.Go(func() {
			for i, u := range units {
				if err := s.release(ctx, u); err != nil {
					if ctx.Err() == nil {
						s.Logger.WarnContext(ctx, "abandoned work is still on the execution node", "execution_node", node,
							"job_id", u.JobID, "unit_id", u.ID, "remaining", len(units)-i, "error", err)
					}
					return
				}
				s.Logger.InfoContext(ctx, "cleaned up abandoned work", "execution_node", node, "job_id", u.JobID, "unit_id", u.ID)
			}
		})
	}
	wg.Wait()
	return nil
}

func (s *Sweeper) release(ctx context.Context, u db.ListAbandonedWorkUnitsRow) error {
	ctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	defer cancel()
	if err := s.Release(ctx, u.ExecutionNode, u.ID); err != nil {
		return err
	}
	return db.New(s.Conn).DeleteWorkUnit(ctx, u.ID)
}
