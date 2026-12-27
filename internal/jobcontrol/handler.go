package jobcontrol

import (
	"context"

	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/runner"
)

// Handler 提供一種工作的內容。
type Handler interface {
	// Prepare 準備要送出的內容。ctx 在工作被取消或 worker 停止時取消。
	//
	// 錯誤是 *Failure 時，它的說明會顯示給使用者；其他錯誤只寫到 log，使用者看到的是一般的說明。兩者都不可以
	// 包含機密。
	Prepare(ctx context.Context, j job.Job) (*Prepared, error)
}

// Prepared 是準備好的內容。
type Prepared struct {
	Job runner.Job
	// Secrets 是注入的機密，在寫入資料庫的指令、環境變數、事件、輸出與錯誤訊息中遮蔽。
	Secrets []string
	// Hosts 是 inventory 中 host 的名稱與 id，用來把事件與結果關聯到 host；沒有 inventory 時是 nil。
	Hosts map[string]int64
	// Close 在送出之後（或沒有送出時）呼叫一次，釋放 Job.PrivateDataDir 使用的資源；可以是 nil。
	Close func() error
}

// Failure 是可以顯示給使用者的失敗原因，工作以 error 結束。
type Failure struct {
	Explanation string
	Err         error // 只寫到 log，可以是 nil
}

func (f *Failure) Error() string {
	if f.Err != nil {
		return f.Explanation + ": " + f.Err.Error()
	}
	return f.Explanation
}

func (f *Failure) Unwrap() error { return f.Err }
