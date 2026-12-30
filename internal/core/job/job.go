package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/bus"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// Type 是工作的類型，值同 AWX 的 unified job type。
type Type string

// 工作的類型。
const (
	TypeJob           Type = "job"
	TypeProjectUpdate Type = "project_update"
	TypeAdHocCommand  Type = "ad_hoc_command"
)

// Status 是工作的狀態，值同 AWX。
type Status string

// 工作的狀態。
const (
	New        Status = "new"        // 已建立，還沒啟動
	Pending    Status = "pending"    // 等待排程
	Waiting    Status = "waiting"    // 已指派執行節點與控制它的 worker
	Running    Status = "running"    // 執行中（包含準備與送出）
	Successful Status = "successful" // 成功
	Failed     Status = "failed"     // 執行完成但失敗，或控制它的 worker 失效
	Error      Status = "error"      // 無法執行
	Canceled   Status = "canceled"   // 已取消
)

// Done 回報工作是否已經結束。
func (s Status) Done() bool {
	return s == Successful || s == Failed || s == Error || s == Canceled
}

// 通知的 channel（ADR 0042）。
const (
	// ChannelSchedule 通知負責者有工作等待排程，或有工作結束而空出容量。沒有 payload。
	ChannelSchedule = "playcue_job_schedule"
	// ChannelWorker 通知 worker 有指派給它的工作，或它控制中的工作要取消。payload 是 worker 的 id。
	ChannelWorker = "playcue_job_worker"
)

// Job 是各類型共用的欄位。各類型自己的欄位在它們的資料表。
type Job struct {
	ID             int64
	Type           Type
	Name           string
	Description    string
	LaunchType     string
	Status         Status
	Failed         bool
	OrganizationID *int64
	Created        time.Time
	Modified       time.Time
	CreatedByID    *int64
	ModifiedByID   *int64
	Started        *time.Time
	Finished       *time.Time
	// Elapsed 是執行的秒數，結束之前是 0。
	Elapsed    float64
	CancelFlag bool // 已要求取消
	CanceledOn *time.Time
	// ExecutionNode 是執行節點，ControllerNode 是控制它的 worker 的節點名稱，指派之後才有。
	ExecutionNode  string
	ControllerNode string
	WorkerID       *int64 // 控制它的 worker 行程，只有 waiting 與 running 時有值
	WorkUnitID     string
	// Args、Cwd、Env 是實際執行的指令（JSON 陣列）、工作目錄與遮蔽後的環境變數。
	Args            string
	Cwd             string
	Env             json.RawMessage
	Explanation     string
	ResultTraceback string
	// HostStatusCounts 是各種結果的 host 數量（JSON 物件），playbook 執行到最後才有。
	HostStatusCounts json.RawMessage
	// ExecutionEnvironmentID 是實際使用的 execution environment，還沒決定或沒有使用時是 nil。
	ExecutionEnvironmentID *int64
}

// EventsSaved 回報事件與輸出是否都已經寫入（AWX 的 event_processing_finished）：worker 寫完事件才結束工作，結束之後
// 不能再寫入。
func (j Job) EventsSaved() bool { return j.Status.Done() }

// Params 是建立工作的內容。
type Params struct {
	Type           Type
	Name           string
	Description    string
	LaunchType     string // 例如 manual、relaunch
	OrganizationID *int64
}

// Create 在交易 tx 中建立狀態為 new 的工作。之後在同一個交易中寫入該類型的資料，再呼叫 Start。
func Create(ctx context.Context, tx pgx.Tx, actor *int64, p Params) (Job, error) {
	row, err := db.New(tx).CreateUnifiedJob(ctx, db.CreateUnifiedJobParams{
		Type: string(p.Type), Name: p.Name, Description: p.Description, LaunchType: p.LaunchType,
		OrganizationID: p.OrganizationID, ActorID: actor,
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" && core.IsActorConstraint(pgErr.ConstraintName) {
		return Job{}, fmt.Errorf("%w (%s)", core.ErrUnknownActor, pgErr.ConstraintName)
	}
	return convert(row), err
}

// Start 把 new 的工作交給排程。
func Start(ctx context.Context, tx pgx.Tx, id int64) error {
	n, err := db.New(tx).QueueUnifiedJob(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("start job %d: %w", id, ErrState)
	}
	return bus.Publish(ctx, tx, ChannelSchedule, "")
}

// ErrState 表示工作目前的狀態不能做這個操作，例如已被取消，或不再由這個 worker 控制。
var ErrState = errors.New("job is not in the expected state")

// Get 回傳工作，不存在時是 core.ErrNotFound。
func Get(ctx context.Context, conn store.Conn, id int64) (Job, error) {
	row, err := db.New(conn).GetUnifiedJob(ctx, id)
	return convert(row), notFound(err)
}

// ByID 回傳 ids 中存在的工作。
func ByID(ctx context.Context, conn store.Conn, ids []int64) (map[int64]Job, error) {
	rows, err := db.New(conn).ListUnifiedJobsByID(ctx, ids)
	jobs := make(map[int64]Job, len(rows))
	for _, row := range rows {
		jobs[row.ID] = convert(row)
	}
	return jobs, err
}

// Cancel 要求取消工作。還沒開始執行時立即變成 canceled；執行中時記下要求並通知控制它的 worker，實際結束後才改變
// 狀態，所以仍可能以 successful 或 failed 結束。已經要求過時不做任何事，已經結束時回傳 ErrState。
func Cancel(ctx context.Context, tx pgx.Tx, id int64) (Job, error) {
	q := db.New(tx)
	row, err := q.LockUnifiedJob(ctx, id)
	if err != nil {
		return Job{}, notFound(err)
	}
	cur := convert(row)
	switch {
	case cur.Status.Done():
		return cur, fmt.Errorf("cancel job %d: %w", id, ErrState)
	case cur.CancelFlag:
		return cur, nil
	case cur.Status == Running:
		if row, err = q.RequestJobCancel(ctx, id); err != nil {
			return Job{}, err
		}
		return convert(row), publishWorker(ctx, tx, *cur.WorkerID)
	}
	if row, err = q.CancelUnstartedJob(ctx, id); err != nil {
		return Job{}, err
	}
	return convert(row), bus.Publish(ctx, tx, ChannelSchedule, "") // waiting 的工作空出容量
}

// Assign 把 pending 的工作 j（在交易 tx 中鎖住）指派給執行節點與 worker。
func Assign(ctx context.Context, tx pgx.Tx, j Job, executionNode string, workerID int64, workerName string) error {
	err := db.New(tx).AssignJob(ctx, db.AssignJobParams{
		ID: j.ID, WorkerID: workerID, ControllerNode: workerName, ExecutionNode: executionNode,
	})
	if err != nil {
		return err
	}
	return publishWorker(ctx, tx, workerID)
}

// LockPending 鎖住並回傳最早的 limit 個 pending 的工作，略過其他交易正在處理的。
func LockPending(ctx context.Context, tx pgx.Tx, limit int) ([]Job, error) {
	rows, err := db.New(tx).LockPendingJobs(ctx, int32(limit)) //nolint:gosec // G115：呼叫端的上限遠小於 int32
	jobs := make([]Job, len(rows))
	for i, row := range rows {
		jobs[i] = convert(row)
	}
	return jobs, err
}

// Claim 讓 worker 開始執行指派給它的工作，並登記之後要送出的 unitID。已被取消或不再指派給它時回傳 ErrState。
//
// 不必另外確認 worker 的登記還在：判定失聯時，刪除登記與改變工作的狀態在同一個交易（Lost）。
func Claim(ctx context.Context, conn store.Conn, id, workerID int64, unitID string) (Job, error) {
	var out Job
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.ClaimJob(ctx, db.ClaimJobParams{ID: id, WorkerID: workerID, WorkUnitID: unitID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("claim job %d: %w", id, ErrState)
		}
		if err != nil {
			return err
		}
		out = convert(row)
		return q.CreateWorkUnit(ctx, db.CreateWorkUnitParams{
			ID: unitID, JobID: id, ExecutionNode: out.ExecutionNode, WorkerID: workerID,
		})
	})
	return out, err
}

// Runtime 是執行端回報的執行內容。Env 要先遮蔽機密。
type Runtime struct {
	Args []string
	Cwd  string
	Env  map[string]string
}

// SetRuntime 記下 worker 控制中的工作的執行內容。
func SetRuntime(ctx context.Context, conn store.Conn, id, workerID int64, r Runtime) error {
	args, err := json.Marshal(r.Args) // NUL 會跳脫成 \u0000，text 可以存放
	if err != nil {
		return err
	}
	env := make(map[string]string, len(r.Env))
	for k, v := range r.Env {
		env[clean(k)] = clean(v)
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return affected(db.New(conn).SetJobRuntime(ctx, db.SetJobRuntimeParams{
		ID: id, WorkerID: workerID, JobArgs: string(args), JobCwd: clean(r.Cwd), JobEnv: envJSON,
	}))
}

// Outcome 是工作的結果。
type Outcome struct {
	Status      Status // 結束的狀態
	Explanation string
	Traceback   string
}

// Finish 結束 worker 控制中的工作。不再由它控制時（已被判定失聯）回傳 ErrState。save 不是 nil 時在同一個交易中執行，
// 寫入工作的成果；它失敗時工作的狀態也不改變。
func Finish(ctx context.Context, conn store.Conn, id, workerID int64, o Outcome, save func(context.Context, pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		err := affected(db.New(tx).FinishJob(ctx, db.FinishJobParams{
			ID: id, WorkerID: workerID, Status: string(o.Status),
			JobExplanation: clean(o.Explanation), ResultTraceback: clean(o.Traceback),
		}))
		if err != nil {
			return err
		}
		if save != nil {
			if err := save(ctx, tx); err != nil {
				return fmt.Errorf("save the result of job %d: %w", id, err)
			}
		}
		return bus.Publish(ctx, tx, ChannelSchedule, "")
	})
}

// SetExecutionEnvironment 記下 worker 控制中的工作使用的 execution environment。
func SetExecutionEnvironment(ctx context.Context, conn store.Conn, id, workerID, environmentID int64) error {
	return affected(db.New(conn).SetJobExecutionEnvironment(ctx, db.SetJobExecutionEnvironmentParams{
		ID: id, WorkerID: workerID, ExecutionEnvironmentID: environmentID,
	}))
}

// DependOn 讓工作 id 等 dependsOn 結束才開始，它沒有成功時 id 也會失敗。在 Start 之前、同一個交易中呼叫。
func DependOn(ctx context.Context, tx pgx.Tx, id, dependsOn int64) error {
	return db.New(tx).AddJobDependency(ctx, db.AddJobDependencyParams{JobID: id, DependsOnID: dependsOn})
}

// FailDependents 把相依的工作沒有成功的 pending 工作標為失敗，回傳它們的 id。
func FailDependents(ctx context.Context, tx pgx.Tx) ([]int64, error) {
	var all []int64
	for { // 失敗的工作可能又有其他工作等待它
		ids, err := db.New(tx).FailDependentJobs(ctx)
		all = append(all, ids...)
		if err != nil || len(ids) == 0 {
			return all, err
		}
	}
}

// Lock 在交易 tx 中鎖住工作並回傳最新的內容，給之後的 Delete 使用。不存在時是 core.ErrNotFound。
func Lock(ctx context.Context, tx pgx.Tx, id int64) (Job, error) {
	row, err := db.New(tx).LockUnifiedJob(ctx, id)
	return convert(row), notFound(err)
}

// Delete 刪除已經結束的工作 j（以 Lock 鎖住），還沒結束時回傳 *core.ActiveJobsError。事件由 Cleaner 之後清除。
// 等待它的工作在它沒有成功時先標為失敗：相依的紀錄會一起刪除，之後排程就看不出來了。
func Delete(ctx context.Context, tx pgx.Tx, j Job) error {
	if !j.Status.Done() {
		return &core.ActiveJobsError{Jobs: []core.ActiveJob{{ID: j.ID, Type: string(j.Type)}}}
	}
	if _, err := FailDependents(ctx, tx); err != nil {
		return err
	}
	return affected(db.New(tx).DeleteUnifiedJob(ctx, j.ID))
}

// LostExplanation 是控制工作的 worker 失效時的說明。
const LostExplanation = "The worker that controlled this job stopped unexpectedly, so the job has been marked as failed."

// Lost 處理控制者已經失效的工作：還沒開始的退回排程，執行中的標為失敗。lostID 是正要在交易 tx 中刪除登記的
// worker，沒有時是 0；登記已經不在的 worker 一律處理。執行端的工作由負責者清除（ADR 0048）。
func Lost(ctx context.Context, tx pgx.Tx, lostID int64) (returned, failed []int64, err error) {
	q := db.New(tx)
	if returned, err = q.ReturnLostJobs(ctx, lostID); err != nil {
		return nil, nil, err
	}
	failed, err = q.FailLostJobs(ctx, db.FailLostJobsParams{LostID: lostID, Explanation: LostExplanation})
	if err != nil {
		return nil, nil, err
	}
	if len(returned)+len(failed) > 0 {
		err = bus.Publish(ctx, tx, ChannelSchedule, "")
	}
	return returned, failed, err
}

// Return 把指派給 worker、還沒開始的工作退回排程，在停止時使用。
func Return(ctx context.Context, conn store.Conn, workerID int64) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		n, err := db.New(tx).ReturnWorkerJobs(ctx, workerID)
		if err != nil || n == 0 {
			return err
		}
		return bus.Publish(ctx, tx, ChannelSchedule, "")
	})
}

func publishWorker(ctx context.Context, tx pgx.Tx, workerID int64) error {
	return bus.Publish(ctx, tx, ChannelWorker, strconv.FormatInt(workerID, 10))
}

func affected(n int64, err error) error {
	if err == nil && n == 0 {
		return ErrState
	}
	return err
}

// Clean 移除 PostgreSQL 的 text 不接受的內容，與寫入時相同；遮蔽之前要先呼叫，否則清理之後機密可能還原。
func Clean(s string) string { return clean(s) }

// clean 移除 PostgreSQL 的 text 與 jsonb 不接受的內容，它們來自執行端。
func clean(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "")
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrNotFound
	}
	return err
}

func convert(r db.UnifiedJob) Job {
	return Job{
		ID: r.ID, Type: Type(r.Type), Name: r.Name, Description: r.Description, LaunchType: r.LaunchType,
		Status: Status(r.Status), Failed: r.Failed, OrganizationID: r.OrganizationID,
		Created: r.Created, Modified: r.Modified, CreatedByID: r.CreatedByID, ModifiedByID: r.ModifiedByID,
		Started: r.Started, Finished: r.Finished, Elapsed: r.Elapsed, CancelFlag: r.CancelFlag, CanceledOn: r.CanceledOn,
		ExecutionNode: r.ExecutionNode, ControllerNode: r.ControllerNode, WorkerID: r.WorkerID, WorkUnitID: r.WorkUnitID,
		Args: r.JobArgs, Cwd: r.JobCwd, Env: r.JobEnv, Explanation: r.JobExplanation, ResultTraceback: r.ResultTraceback,
		HostStatusCounts: r.HostStatusCounts, ExecutionEnvironmentID: r.ExecutionEnvironmentID,
	}
}
