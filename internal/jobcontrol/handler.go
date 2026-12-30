package jobcontrol

import (
	"archive/zip"
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/runner"
)

// Handler 提供一種工作的內容。
type Handler interface {
	// Prepare 準備要送出的內容。ctx 在工作被取消或 worker 停止時取消。log 把一段輸出寫成工作的事件，排在執行端的事件
	// 之前；內容不可以包含機密。
	//
	// 錯誤是 *Failure 時，它的說明會顯示給使用者；其他錯誤只寫到 log，使用者看到的是一般的說明。兩者都不可以
	// 包含機密。
	Prepare(ctx context.Context, j job.Job, log func(string)) (*Prepared, error)
}

// Prepared 是準備好的內容。
type Prepared struct {
	Job runner.Job
	// Secrets 是注入的機密，在寫入資料庫的指令、環境變數、事件、輸出與錯誤訊息中遮蔽。
	Secrets []string
	// Hosts 是 inventory 中 host 的名稱與 id，用來把事件與結果關聯到 host；沒有 inventory 時是 nil。
	Hosts map[string]int64
	// ExecutionEnvironmentID 是使用的 execution environment，沒有使用時是 nil。
	ExecutionEnvironmentID *int64
	// Local 表示 worker 已經完成工作，不必送到執行節點，結果是成功。這時不使用 Job、Hosts 與 Artifacts。
	Local bool
	// Artifacts 在執行成功時收到 artifacts/<ident> 的內容，zip.Reader 只在呼叫期間有效；可以是 nil。內容不可信任。
	// ctx 與錯誤同 Prepare；失敗時工作也失敗。
	Artifacts func(ctx context.Context, r *zip.Reader) error
	// Save 在工作成功時，與工作的狀態在同一個交易中寫入成果；可以是 nil。可能因為重試而呼叫多次。
	Save func(ctx context.Context, tx pgx.Tx) error
	// Close 在不再使用這些內容時呼叫一次，釋放 Job.PrivateDataDir 等使用的資源；可以是 nil。有 Artifacts 時在工作結束
	// 之後呼叫，沒有時在送出之後。
	Close func() error
}

// Failure 是可以顯示給使用者的失敗原因，工作以 error 結束。
type Failure struct {
	Explanation string
	// Failed 為 true 時工作以 failed 結束：問題在工作的內容（例如 git 的網址），不是無法執行。
	Failed bool
	Err    error // 只寫到 log，可以是 nil
}

func (f *Failure) Error() string {
	if f.Err != nil {
		return f.Explanation + ": " + f.Err.Error()
	}
	return f.Explanation
}

func (f *Failure) Unwrap() error { return f.Err }
