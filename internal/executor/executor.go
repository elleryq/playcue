package executor

import (
	"context"
	"errors"
	"io"

	"github.com/elleryq/playcue/internal/runner"
)

// Executor 把工作送到執行端。實作必須可以被多個 goroutine 同時使用。
//
// 同時執行的 job 數（預設 10，見 ADR 0005）由呼叫端（scheduler）控制，
// 不在執行器內限制。
type Executor interface {
	// Submit 送出工作並立即回傳，不等工作完成。ctx 只用於送出的過程；
	// 工作送出後的生命週期以 Work 的方法控制。
	Submit(ctx context.Context, job runner.Job) (Work, error)
}

// Work 是一個已送出的工作，對應 receptor 的 work unit 或一個 Kubernetes pod。
// 實作必須可以被多個 goroutine 同時使用。
type Work interface {
	// ID 是執行端的工作識別碼（例如 receptor 的 unit ID、pod 名稱），
	// 會記錄在 job 上，方便追查。
	ID() string

	// Results 回傳 worker 的輸出串流（status、event、artifacts、eof），
	// 交給 runner.Process 解析。串流會持續到 worker 結束；每次呼叫都從頭
	// 開始讀，因此斷線後可以重新讀取。ctx 取消時，讀取會以 ctx 的錯誤結束。
	// 呼叫端讀完後必須 Close。
	Results(ctx context.Context) (io.ReadCloser, error)

	// Status 回傳工作目前的狀態。
	Status(ctx context.Context) (Status, error)

	// Cancel 要求停止工作。worker 收到後會中止 ansible-playbook，結果串流
	// 仍會正常結束，最後的 status 為 canceled 或 failed。對已結束的工作
	// 呼叫 Cancel 不是錯誤。
	Cancel(ctx context.Context) error

	// Release 釋放執行端的資源（receptor 的 work unit、pod、暫存檔）。
	// 工作還在執行時會先停止。Release 之後不可再呼叫其他方法。
	Release(ctx context.Context) error
}

// State 是工作在執行端的狀態，對應 receptor 的 work unit 狀態。
//
// 這是「搬運」的狀態，不是 job 的結果：playbook 失敗時 worker 也會以非 0
// 結束，State 為 Failed，job 的結果仍以 runner.Process 解析出的 status 與
// rc 為準。
type State int

// 工作的狀態。
const (
	Pending   State = iota // 已送出，尚未開始執行
	Running                // 執行中
	Succeeded              // worker 以 0 結束
	Failed                 // worker 以非 0 結束，或無法啟動
	Canceled               // 已取消
)

func (s State) String() string {
	switch s {
	case Pending:
		return "pending"
	case Running:
		return "running"
	case Succeeded:
		return "succeeded"
	case Failed:
		return "failed"
	case Canceled:
		return "canceled"
	default:
		return "unknown"
	}
}

// Done 回傳工作是否已經結束。
func (s State) Done() bool { return s == Succeeded || s == Failed || s == Canceled }

// Status 是工作的狀態與說明。
type Status struct {
	State State
	// Detail 是執行端提供的說明，例如結束碼或無法啟動的原因。
	Detail string
}

// ErrReleased 表示工作已經 Release。
var ErrReleased = errors.New("executor: work has been released")
