package scheduler

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/bus"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	// DefaultInterval 是沒有收到通知時重新檢查的間隔。
	DefaultInterval = 10 * time.Second
	// lockID 是排程的交易取得的 advisory lock，不可與 bus、store 的相同。
	lockID int64 = 0x706c617973 // "plays"
	// workerMaxAge 是心跳多久沒更新就不再指派工作；判定失聯需要 60 秒，在那之前就避開它。
	workerMaxAge = 30 * time.Second
	// timeout 是一次排程的時間上限，資料庫連線沒有回應時不會一直卡住。
	timeout = 30 * time.Second
)

// 等待排程的說明。第一個同 AWX。
const (
	NoCapacity = "This job is not ready to start because there is not enough available capacity."
	NoWorker   = "This job is not ready to start because no worker is connected to the execution nodes."
	NoNode     = "This job is not ready to start because no execution node is configured."
)

// Node 是執行節點。
type Node struct {
	Name string
	// Capacity 是同時執行的工作數上限；0 表示只受全部節點合計的上限限制。
	Capacity int
}

// ParseNode 解析 name 或 name=capacity。
func ParseNode(s string) (Node, error) {
	name, capacity, limited := strings.Cut(s, "=")
	n := Node{Name: strings.TrimSpace(name)}
	if n.Name == "" {
		return Node{}, fmt.Errorf("execution node %q: name is required", s)
	}
	if limited {
		v, err := strconv.ParseUint(strings.TrimSpace(capacity), 10, 16)
		if err != nil || v == 0 {
			return Node{}, fmt.Errorf("execution node %q: capacity must be an integer between 1 and 65535", s)
		}
		n.Capacity = int(v)
	}
	return n, nil
}

// Scheduler 依建立的順序指派工作。
type Scheduler struct {
	Conn   store.Conn
	Logger *slog.Logger
	// Nodes 回傳可以執行 j 的節點，依偏好的順序。之後的 instance group 在這裡決定。
	Nodes func(j job.Job) []Node
	// Limit 回傳所有節點合計的上限。
	Limit func(ctx context.Context) (int64, error)
	// Wake 訂閱 job.ChannelSchedule。
	Wake *bus.Subscription
	// Interval 為 0 時使用 DefaultInterval。
	Interval time.Duration
}

// Run 在收到通知時與定期指派工作，直到 ctx 取消。
func (s *Scheduler) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := s.schedule(ctx); err != nil && ctx.Err() == nil {
			s.Logger.ErrorContext(ctx, "schedule jobs", "error", err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, cmp.Or(s.Interval, DefaultInterval))
		_, _ = s.Wake.Next(waitCtx) // 逾時也重新檢查
		cancel()
	}
}

// schedule 在一個交易中處理失去控制者的工作並指派等待中的工作。
func (s *Scheduler) schedule(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	limit, err := s.Limit(ctx) // 在交易外讀取，避免多用一條連線
	if err != nil {
		return err
	}
	var logs []func()
	err = pgx.BeginFunc(ctx, s.Conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.LockScheduling(ctx, lockID); err != nil {
			return err
		}
		// worker 正常結束時會自己處理，這裡處理沒有寫入成功的（例如當時資料庫無法使用）。
		returned, failed, err := job.Lost(ctx, tx, 0)
		if err != nil {
			return fmt.Errorf("handle jobs without a worker: %w", err)
		}
		if len(returned)+len(failed) > 0 {
			logs = append(logs, func() {
				s.Logger.WarnContext(ctx, "jobs lost their worker", "returned", returned, "failed", failed)
			})
		}
		if failed, err = job.FailDependents(ctx, tx); err != nil {
			return fmt.Errorf("fail jobs whose dependencies failed: %w", err)
		}
		if len(failed) > 0 {
			logs = append(logs, func() { s.Logger.InfoContext(ctx, "failed jobs whose dependencies did not succeed", "job_ids", failed) })
		}
		assigned, err := s.assign(ctx, tx, int(limit))
		for _, a := range assigned {
			logs = append(logs, func() {
				s.Logger.InfoContext(ctx, "assigned job", "job_id", a.job, "execution_node", a.node, "controller_node", a.worker)
			})
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, log := range logs {
		log()
	}
	return nil
}

type assignment struct {
	job          int64
	node, worker string
}

func (s *Scheduler) assign(ctx context.Context, tx pgx.Tx, limit int) ([]assignment, error) {
	q := db.New(tx)
	workers, err := q.ListSchedulableWorkers(ctx, workerMaxAge.Seconds())
	if err != nil {
		return nil, fmt.Errorf("list workers: %w", err)
	}
	active, err := q.ListAssignedJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list running jobs: %w", err)
	}
	onNode, onWorker := map[string]int{}, map[int64]int{}
	for _, a := range active {
		onNode[a.ExecutionNode]++
		onWorker[a.WorkerID]++
	}
	free := limit - len(active)
	// 前面的工作可能受節點限制而不能執行，多讀取一些，讓後面的不必等它們。
	pending, err := job.LockPending(ctx, tx, limit+100)
	if err != nil {
		return nil, fmt.Errorf("list pending jobs: %w", err)
	}
	var out []assignment
	// 不是因為容量而等待的工作，依原因分組。
	waiting := map[string][]int64{NoNode: {}, NoWorker: {}}
	blocked, err := q.ListBlockedJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list blocked jobs: %w", err)
	}
	for _, b := range blocked {
		// 說明同 AWX，其中的類型是 model 的名稱。
		reason := fmt.Sprintf("waiting for %s-%d to finish", strings.ReplaceAll(b.BlockerType, "_", ""), b.BlockerID)
		waiting[reason] = append(waiting[reason], b.ID)
	}
	for _, j := range pending {
		if free <= 0 {
			break
		}
		nodes := s.Nodes(j)
		if len(nodes) == 0 {
			waiting[NoNode] = append(waiting[NoNode], j.ID)
			continue
		}
		nodes = slices.DeleteFunc(slices.Clone(nodes), func(n Node) bool {
			return !slices.ContainsFunc(workers, func(w db.ListSchedulableWorkersRow) bool { return slices.Contains(w.ExecutionNodes, n.Name) })
		})
		if len(nodes) == 0 {
			waiting[NoWorker] = append(waiting[NoWorker], j.ID)
			continue
		}
		node, ok := pickNode(nodes, onNode, limit)
		if !ok {
			continue
		}
		var w *db.ListSchedulableWorkersRow // 至少有一個 worker 連得到 node
		for i, c := range workers {
			if slices.Contains(c.ExecutionNodes, node) && (w == nil || onWorker[c.ID] < onWorker[w.ID]) {
				w = &workers[i]
			}
		}
		if err := job.Assign(ctx, tx, j, node, w.ID, w.Name); err != nil {
			return nil, fmt.Errorf("assign job %d: %w", j.ID, err)
		}
		onNode[node]++
		onWorker[w.ID]++
		free--
		out = append(out, assignment{j.ID, node, w.Name})
	}
	other := []int64{}
	for reason, ids := range waiting {
		if err := q.ExplainPendingJobs(ctx, db.ExplainPendingJobsParams{Explanation: reason, JobIds: ids, Listed: true}); err != nil {
			return nil, err
		}
		other = append(other, ids...)
	}
	return out, q.ExplainPendingJobs(ctx, db.ExplainPendingJobsParams{Explanation: NoCapacity, JobIds: other, Listed: false})
}

// pickNode 選擇剩餘容量最多的節點，相同時選前面的。
func pickNode(nodes []Node, running map[string]int, limit int) (name string, ok bool) {
	best := 0
	for _, n := range nodes {
		if free := min(cmp.Or(n.Capacity, limit), limit) - running[n.Name]; free > best {
			best, name = free, n.Name
		}
	}
	return name, best > 0
}
