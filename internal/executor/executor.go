package executor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"

	"github.com/elleryq/playcue/internal/runner"
)

// Executor 把工作送到執行端。實作必須可以被多個 goroutine 同時使用。
//
// 同時執行的 job 數（預設 10，見 ADR 0005）由呼叫端（scheduler）控制，
// 不在執行器內限制。
type Executor interface {
	// Submit 送出工作，回傳時 job（kwargs 與 private data dir）已完整送到
	// 執行端，但不等工作完成。送出失敗時回傳錯誤，並清除執行端的資源。
	// ctx 只用於送出的過程；送出後的生命週期以 Work 的方法控制。
	//
	// id 是執行端的工作識別碼，由呼叫端以 NewID 產生並先寫入資料庫，行程在送出途中
	// 失效時才知道要清除什麼（ADR 0048）。
	Submit(ctx context.Context, id string, job runner.Job) (Work, error)
}

// NewID 產生 job 的工作識別碼，只含英文字母與數字（receptor 的限制），每次都不同。
func NewID(jobID int64) string { return fmt.Sprintf("job%dx%s", jobID, rand.Text()) }

// Work 是一個已送出的工作，對應 receptor 的 work unit 或一個 Kubernetes pod。
// 實作必須可以被多個 goroutine 同時使用。
type Work interface {
	// ID 是 Submit 的 id。
	ID() string

	// Results 回傳 worker 的輸出串流（status、event、artifacts、eof），
	// 交給 runner.Process 解析。串流會持續到 worker 結束；每次呼叫都從頭
	// 開始讀，因此斷線後可以重新讀取。ctx 取消時，讀取會以 ctx 的錯誤結束。
	// 呼叫端讀完後必須 Close。
	//
	// 因為從頭讀，重新讀取時已處理過的 event 會再出現一次；呼叫端寫入 event
	// 時必須以 counter／uuid 去除重複。（Kubernetes 執行器以 attach 取得的
	// stdout 無法重讀，實作時需改用 pod log 或自行保存輸出。）
	Results(ctx context.Context) (io.ReadCloser, error)

	// Status 回傳工作目前的狀態。
	Status(ctx context.Context) (Status, error)

	// Cancel 要求停止工作，不等工作結束。對已結束或已取消的工作呼叫
	// Cancel 不是錯誤。
	//
	// 是否已取消以 Status 的 Canceled 為準：結果串流可能以 canceled status
	// 加上 eof 正常結束（executortest 送 SIGTERM 時是這樣），也可能沒有 eof
	// 就中斷（例如 pod 被刪除）。receptor 的行為在 PoC（#12）時確認。
	Cancel(ctx context.Context) error

	// Release 釋放執行端的資源（receptor 的 work unit、pod、暫存檔）。
	// 工作還在執行時會強制停止，並等待停止完成或 ctx 結束。Release 之後
	// 其他方法回傳 ErrReleased；重複呼叫 Release 不是錯誤。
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
