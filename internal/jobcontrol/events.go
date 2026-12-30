package jobcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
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
// 所以一定要移除，包含 ansible 寫到一半被強制結束、沒有結尾的（eyJ 是 {" 的 base64），不論後面有沒有其他輸出。
var embeddedData = regexp.MustCompile(
	`\x1b\[K(?:(?:[A-Za-z0-9+/=]+\x1b\[\d+D)+(?:\x1b\[K|[A-Za-z0-9+/=]*(?:\x1b(?:\[\d*)?$)?)|eyJ[A-Za-z0-9+/=]*(?:\x1b(?:\[\d*)?$)?)`)

// eventWriter 把一個工作的事件分批寫入資料庫。資料庫暫時無法使用時一直重試，這段期間 add 會等待，結果留在執行器的
// 檔案中，不會累積在記憶體。
type eventWriter struct {
	*run
	job   job.Job
	hosts map[string]int64
	// counter 與 lines 是 log 已經使用的編號與行數，執行端的事件接在後面。
	counter, lines int64

	in       chan job.Event
	done     chan struct{}
	ctx      context.Context // 取消時放棄重試
	giveUp   context.CancelFunc
	prepared bool // 分割已經存在
	lost     bool // 不再控制這個工作，或已放棄，之後的事件都丟棄
	// rejectedSince 是資料庫開始持續拒絕寫入的時間，沒有時是零值。
	rejectedSince time.Time
	// unsaved 表示有事件沒有寫入，由 loop 設定；invalid 表示有事件無法轉換，由 add 設定。
	unsaved, invalid bool
}

func (r *run) newEventWriter(ctx context.Context, j job.Job) *eventWriter {
	w := &eventWriter{run: r, job: j, in: make(chan job.Event), done: make(chan struct{})}
	w.ctx, w.giveUp = context.WithCancel(context.WithoutCancel(ctx))
	go w.loop()
	return w
}

// setHosts 設定 inventory 的 host，在 add 之前呼叫。
func (w *eventWriter) setHosts(hosts map[string]int64) { w.hosts = hosts }

// log 把控制平面的一段輸出寫成 verbose 事件，在 add 之前呼叫。
func (w *eventWriter) log(ctx context.Context, text string) {
	text = strings.TrimRight(w.mask.text(job.Clean(text)), "\r\n")
	n := int64(strings.Count(text, "\n") + 1)
	e, err := job.NewEvent(job.EventInput{
		Event: "verbose", Counter: w.counter + 1, UUID: uuid.NewString(), Stdout: text,
		StartLine: w.lines, EndLine: w.lines + n, Created: time.Now(),
	}, nil)
	if err != nil {
		w.logger.WarnContext(ctx, "discard invalid job event", "error", err)
		w.invalid = true
		return
	}
	w.counter++
	w.lines += n
	select {
	case w.in <- e:
	case <-ctx.Done():
	}
}

// add 交出執行端的一個事件，ctx 取消時不再等待。
func (w *eventWriter) add(ctx context.Context, ev runner.Event) error {
	ev.Counter += w.counter
	ev.StartLine += w.lines
	ev.EndLine += w.lines
	e, err := w.convert(ev)
	if err != nil {
		w.logger.WarnContext(ctx, "discard invalid job event", "counter", ev.Counter, "error", err)
		w.invalid = true
		return nil
	}
	select {
	case w.in <- e:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// close 等所有的事件寫入，回報是否全部寫入。登記期間結束之後只再等一段時間，並留下寫入結果的時間。
func (w *eventWriter) close() (complete bool) {
	defer w.giveUp()
	defer w.afterEnd(w.limits.stop*3/2, w.giveUp)()
	close(w.in)
	<-w.done
	return !w.unsaved && !w.invalid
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

// save 寫入一批事件，連線的問題會重試。資料庫不接受其中的內容時逐一寫入，只丟棄有問題的；資料庫可以使用、
// 卻持續拒絕或來不及寫入（例如沒有建立分割的權限）時，經過 limits.unreachable 就放棄，不讓工作停在 running。
func (w *eventWriter) save(events []job.Event) {
	for len(events) > 0 && !w.lost {
		err := w.trySave(events)
		pgErr, rejected := errors.AsType[*pgconn.PgError](err)
		switch {
		case err == nil:
			w.rejectedSince = time.Time{}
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
			w.unsaved = true
			return
		case !w.rejected(pgErr, err):
			w.rejectedSince = time.Time{}
		case w.rejectedSince.IsZero():
			w.rejectedSince = time.Now()
		case time.Since(w.rejectedSince) >= w.limits.unreachable:
			w.logger.ErrorContext(w.ctx, "the database keeps rejecting job events; the remaining events were discarded", "error", err)
			w.lost, w.unsaved = true, true
			return
		}
		w.logger.WarnContext(w.ctx, "save job events", "error", err)
		select {
		case <-w.ctx.Done():
			w.logger.ErrorContext(w.ctx, "job events were not saved before the worker stopped", "count", len(events))
			w.lost, w.unsaved = true, true
		case <-time.After(w.limits.retry):
		}
	}
}

// rejected 回報 err 是資料庫可以使用、卻不能寫入。連不上、正在啟動或停止、資源不足、唯讀等都是暫時無法使用，不算在內。
func (w *eventWriter) rejected(pgErr *pgconn.PgError, err error) bool {
	if pgErr != nil {
		const queryCanceled, readOnly = "57014", "25006"
		switch c := pgErr.Code; {
		case c == queryCanceled:
			return true
		case c == readOnly, strings.HasPrefix(c, "08"), strings.HasPrefix(c, "53"), strings.HasPrefix(c, "57"):
			return false
		}
		return true
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// 逾時：資料庫沒有回應，或這一批太慢。
	ctx, cancel := context.WithTimeout(w.ctx, dbTimeout)
	defer cancel()
	_, pingErr := w.Conn.Exec(ctx, "SELECT 1")
	return pingErr == nil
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
	object, _ := data.(map[string]any)
	verbosity, _ := raw.Verbosity.Int64()
	created, err := parseCreated(ev.Created)
	if err != nil {
		created = time.Now()
	}
	return job.NewEvent(job.EventInput{
		Event: ev.Event, Counter: ev.Counter, UUID: ev.UUID, ParentUUID: ev.ParentUUID,
		Stdout: w.mask.text(embeddedData.ReplaceAllString(job.Clean(ev.Stdout), "")), Verbosity: verbosity,
		StartLine: ev.StartLine, EndLine: ev.EndLine, Created: created, Data: w.mask.event(object, w.hosts),
	}, w.hosts)
}

// parseCreated 解析 Python 的 isoformat，沒有時區時是 UTC。
func parseCreated(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05.999999999", s)
}
