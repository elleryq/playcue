package jobcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/runner"
)

const (
	// 一批事件的上限，達到任一個時寫入。
	batchEvents = 500
	batchBytes  = 4 << 20
	// batchDelay 是事件最多等多久才寫入，決定執行中的輸出多快看得到（同 AWX）。
	batchDelay = time.Second
	// eventTimeout 是寫入一批的時間上限。一個事件最大可以有 64 MiB，所以比 dbTimeout 長。
	eventTimeout = time.Minute
)

// embeddedData 是 ansible-runner 的 callback 夾在輸出中的事件內容（base64），正常時 worker 已經移除。它沒有經過遮蔽，
// 所以一定要移除。
var embeddedData = regexp.MustCompile(`\x1b\[K(?:[A-Za-z0-9+/=]+\x1b\[\d+D)+\x1b\[K`)

// eventWriter 把一個工作的事件分批寫入資料庫。資料庫暫時無法使用時一直重試，這段期間 add 會等待，結果留在執行器的
// 檔案中，不會累積在記憶體。
type eventWriter struct {
	*run
	job   job.Job
	hosts map[string]int64

	in       chan job.Event
	done     chan struct{}
	ctx      context.Context // 取消時放棄重試
	giveUp   context.CancelFunc
	prepared bool // 分割已經存在
	lost     bool // 不再控制這個工作，或已放棄，之後的事件都丟棄
	// incomplete 表示有事件沒有寫入，close 之後才能讀取。
	incomplete bool
}

func (r *run) newEventWriter(ctx context.Context, j job.Job) *eventWriter {
	w := &eventWriter{run: r, job: j, hosts: r.hosts, in: make(chan job.Event), done: make(chan struct{})}
	w.ctx, w.giveUp = context.WithCancel(context.WithoutCancel(ctx))
	go w.loop()
	return w
}

// add 交出一個事件，ctx 取消時不再等待。
func (w *eventWriter) add(ctx context.Context, ev runner.Event) error {
	e, err := w.convert(ev)
	if err != nil {
		w.logger.WarnContext(ctx, "discard invalid job event", "counter", ev.Counter, "error", err)
		return nil
	}
	select {
	case w.in <- e:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// close 等所有的事件寫入。登記期間結束之後只再等一段時間。
func (w *eventWriter) close() {
	defer w.giveUp()
	defer w.afterEnd(w.giveUp)()
	close(w.in)
	<-w.done
}

func (w *eventWriter) loop() {
	defer close(w.done)
	var (
		batch []job.Event
		size  int
		due   <-chan time.Time
	)
	flush := func() {
		w.save(batch)
		batch, size, due = nil, 0, nil
	}
	for {
		select {
		case e, ok := <-w.in:
			if !ok {
				flush()
				return
			}
			if len(batch) == 0 {
				due = time.After(batchDelay)
			}
			batch = append(batch, e)
			if size += len(e.Data) + len(e.Stdout); size >= batchBytes || len(batch) >= batchEvents {
				flush()
			}
		case <-due:
			flush()
		}
	}
}

// save 寫入一批事件，連線的問題會重試。資料庫不接受其中的內容時逐一寫入，只丟棄有問題的；一直因為其他原因拒絕
// （例如沒有建立分割的權限）時，經過 limits.unreachable 就放棄，不讓工作停在 running。
func (w *eventWriter) save(events []job.Event) {
	begin := time.Now()
	for len(events) > 0 && !w.lost {
		err := w.trySave(events)
		pgErr, rejected := errors.AsType[*pgconn.PgError](err)
		switch {
		case err == nil:
			return
		case errors.Is(err, job.ErrState):
			w.logger.WarnContext(w.ctx, "job is no longer controlled by this worker; its events were discarded")
			w.lost = true
			return
		case rejected && !retryable(pgErr.Code) && len(events) > 1:
			for i := range events {
				w.save(events[i : i+1])
			}
			return
		case rejected && !retryable(pgErr.Code):
			// 不記錄錯誤的 Detail，可能含有事件的內容。
			w.logger.ErrorContext(w.ctx, "job event was not saved", "counter", events[0].Counter, "code", pgErr.Code)
			w.incomplete = true
			return
		case rejected && time.Since(begin) >= w.limits.unreachable:
			w.logger.ErrorContext(w.ctx, "the database keeps rejecting job events; the remaining events were discarded", "error", err)
			w.lost, w.incomplete = true, true
			return
		}
		w.logger.WarnContext(w.ctx, "save job events", "error", err)
		select {
		case <-w.ctx.Done():
			w.logger.ErrorContext(w.ctx, "job events were not saved before the worker stopped", "count", len(events))
			w.lost, w.incomplete = true, true
		case <-time.After(w.limits.retry):
		}
	}
}

func (w *eventWriter) trySave(events []job.Event) error {
	ctx, cancel := context.WithTimeout(w.ctx, eventTimeout)
	defer cancel()
	if !w.prepared {
		if err := job.PrepareEvents(ctx, w.Conn, w.job); err != nil {
			return err
		}
		w.prepared = true
	}
	return job.SaveEvents(ctx, w.Conn, w.job, w.workerID, events)
}

// retryable 回報錯誤是不是與內容無關。資料例外（22）與違反限制（23）以外的都重試，例如連線中斷、資源不足或權限設定
// 錯誤，修正之後不會遺漏事件。
func retryable(code string) bool {
	return len(code) < 2 || code[:2] != "22" && code[:2] != "23" && code[:2] != "54"
}

func (w *eventWriter) convert(ev runner.Event) (job.Event, error) {
	var raw struct {
		Data      json.RawMessage `json:"event_data"`
		Verbosity json.Number     `json:"verbosity"`
	}
	if err := json.Unmarshal(ev.Raw, &raw); err != nil {
		return job.Event{}, err
	}
	var data any
	if len(raw.Data) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw.Data))
		dec.UseNumber() // 不改變數字的精確度
		if err := dec.Decode(&data); err != nil {
			return job.Event{}, err
		}
	}
	object, _ := w.mask.value(data).(map[string]any)
	verbosity, _ := raw.Verbosity.Int64()
	created, err := parseCreated(ev.Created)
	if err != nil {
		created = time.Now()
	}
	return job.NewEvent(job.EventInput{
		Event: ev.Event, Counter: ev.Counter, UUID: ev.UUID, ParentUUID: ev.ParentUUID,
		Stdout: w.mask.text(embeddedData.ReplaceAllString(ev.Stdout, "")), Verbosity: verbosity,
		StartLine: ev.StartLine, EndLine: ev.EndLine, Created: created, Data: object,
	}, w.hosts)
}

// parseCreated 解析 Python 的 isoformat，沒有時區時是 UTC。
func parseCreated(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05.999999999", s)
}
