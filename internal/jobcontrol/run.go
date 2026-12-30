package jobcontrol

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
	"github.com/elleryq/playcue/internal/store/db"
)

// 顯示給使用者的說明。
const (
	explainInternal = "The job could not be started because of an internal error. See the worker log for details."
	explainStopped  = "The job was stopped because the worker that controlled it was shutting down."
	// 沒有人要求取消，ansible-runner 卻回報被取消，同 AWX。
	explainSignal      = "The running ansible process received a shutdown signal."
	explainUnended     = "The job was canceled, but the execution node did not confirm that it stopped."
	explainUnreachable = "The connection to the execution node was lost and did not recover in time."
	explainIncomplete  = "Some of the output and events of this job could not be saved. See the worker log for details."
	explainNoResult    = "The execution node did not return a complete result."
)

// run 是一個執行中的工作。
type run struct {
	*session
	id     int64
	unitID string
	logger *slog.Logger
	mask   masker
	hosts  map[string]int64 // Prepared.Hosts
	events *eventWriter
	// artifacts 與 save 是 Prepared 的同名欄位。
	artifacts func(context.Context, *zip.Reader) error
	save      func(context.Context, pgx.Tx) error
	// closePrepared 是 Prepared.Close，還沒呼叫時不是 nil。
	closePrepared func() error
	// submitted 表示曾經嘗試送出，執行端可能有工作。
	submitted bool
}

// do 執行工作並寫入結果，再釋放執行端的資源。done 在結果寫入之後呼叫，可能呼叫兩次。
func (r *run) do(ctx context.Context, done func()) {
	defer done()
	claimCtx, cancel := context.WithTimeout(ctx, dbTimeout)
	j, err := job.Claim(claimCtx, r.Conn, r.id, r.workerID, r.unitID)
	cancel()
	if errors.Is(err, job.ErrState) {
		return // 已被取消或退回
	}
	if err != nil {
		r.logError(ctx, "claim job", err) // 還是 waiting，或結果不明，由下一輪的 poll 處理
		return
	}
	r.logger.InfoContext(ctx, "started job", "type", j.Type, "execution_node", j.ExecutionNode, "unit_id", r.unitID)

	work, outcome := r.execute(ctx, j)
	switch err := r.finish(ctx, outcome); {
	case errors.Is(err, job.ErrState):
		r.logger.WarnContext(ctx, "job is no longer controlled by this worker; its result was discarded")
	case err != nil:
		r.logger.ErrorContext(ctx, "job result was not saved", "error", err)
	default:
		r.logger.InfoContext(ctx, "finished job", "status", outcome.Status)
	}
	done()
	r.release(ctx, work)
}

// execute 準備、送出並等待工作結束，回傳之前寫完所有的事件，工作結束時才看得到完整的輸出。沒有送出時 work 是 nil。
func (r *run) execute(ctx context.Context, j job.Job) (work executor.Work, o job.Outcome) {
	r.mask = newMasker(nil)
	r.events = r.newEventWriter(ctx, j)
	defer func() {
		r.closeContent(ctx)
		if !r.events.close() {
			o.Explanation = strings.TrimSpace(o.Explanation + " " + explainIncomplete)
		}
	}()
	work, err := r.submit(ctx, j)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, interrupted(ctx, job.Outcome{})
	case err != nil:
		r.logger.ErrorContext(ctx, "start job", "error", r.mask.text(err.Error()))
		return nil, r.failure(err)
	case work == nil: // Prepared.Local
		return nil, job.Outcome{Status: job.Successful}
	}
	return work, r.follow(ctx, j, work)
}

// failure 是準備或處理 artifacts 失敗的結果。
func (r *run) failure(err error) job.Outcome {
	f, ok := errors.AsType[*Failure](err)
	switch {
	case !ok:
		return job.Outcome{Status: job.Error, Explanation: explainInternal}
	case f.Failed:
		return job.Outcome{Status: job.Failed, Explanation: r.mask.text(f.Explanation)}
	}
	return job.Outcome{Status: job.Error, Explanation: r.mask.text(f.Explanation)}
}

// closeContent 釋放 Prepared 的資源，只有第一次呼叫有作用。
func (r *run) closeContent(ctx context.Context) {
	if r.closePrepared == nil {
		return
	}
	if err := r.closePrepared(); err != nil {
		r.logger.WarnContext(ctx, "release prepared job content", "error", err)
	}
	r.closePrepared = nil
}

// submit 準備並送出工作；不需要送出時回傳的 work 是 nil。
func (r *run) submit(ctx context.Context, j job.Job) (work executor.Work, err error) {
	h, ok := r.Handlers[j.Type]
	if !ok {
		return nil, &Failure{Explanation: fmt.Sprintf("Jobs of type %s are not supported.", j.Type)}
	}
	p, err := h.Prepare(ctx, j, func(s string) { r.events.log(ctx, s) })
	if err != nil {
		return nil, fmt.Errorf("prepare: %w", err)
	}
	r.mask, r.hosts = newMasker(p.Secrets), p.Hosts
	r.events.setHosts(p.Hosts)
	r.artifacts, r.save, r.closePrepared = p.Artifacts, p.Save, p.Close
	if p.Artifacts == nil {
		defer r.closeContent(ctx)
	}
	if p.ExecutionEnvironmentID != nil {
		dbCtx, cancel := context.WithTimeout(ctx, dbTimeout)
		err := job.SetExecutionEnvironment(dbCtx, r.Conn, r.id, r.workerID, *p.ExecutionEnvironmentID)
		cancel()
		if err != nil {
			r.logger.WarnContext(ctx, "save the execution environment of the job", "error", err) // 只是顯示用的資料
		}
	}
	if p.Local {
		return nil, nil //nolint:nilnil // 沒有送出，見上面的說明
	}
	ex, err := r.Executor(j.ExecutionNode)
	if err == nil {
		r.submitted = true
		work, err = ex.Submit(ctx, r.unitID, p.Job)
	}
	if err != nil {
		return nil, &Failure{Explanation: fmt.Sprintf("The job could not be sent to execution node %s.", j.ExecutionNode), Err: err}
	}
	return work, nil
}

// follow 讀取結果直到工作結束。ctx 取消時要求停止，並在時限內繼續讀取，讓已經產生的結果保留下來。執行節點消失時
// receptor 會無限重試，所以另外檢查能不能連線。
func (r *run) follow(ctx context.Context, j job.Job, work executor.Work) job.Outcome {
	readCtx, stopReading := context.WithCancel(context.WithoutCancel(ctx))
	defer stopReading()
	type result struct {
		runner.Result
		err error
	}
	results := make(chan result, 1)
	go func() {
		res, err := r.process(readCtx, ctx, work)
		results <- result{res, err}
	}()

	lost, stopWatch := r.watchNode(j.ExecutionNode)
	defer stopWatch()
	unreachable := false
	var res result
	select {
	case res = <-results:
	case <-lost:
		unreachable = true
		stopReading()
		res = <-results
	case <-ctx.Done():
		// 使用者取消之後 worker 才停止時，不等完取消的時限。
		defer r.afterEnd(r.limits.stop, stopReading)()
		limit := r.limits.stop
		if errors.Is(context.Cause(ctx), errCanceled) {
			limit = r.limits.cancel
		}
		timer := time.AfterFunc(limit, stopReading)
		defer timer.Stop()
		cancelCtx, cancel := context.WithTimeout(readCtx, limit)
		defer cancel()
		if err := work.Cancel(cancelCtx); err != nil {
			r.logger.WarnContext(ctx, "cancel work", "error", err)
		}
		res = <-results
	}
	if res.err == nil {
		return r.outcome(ctx, res.Result)
	}
	r.logger.WarnContext(ctx, "job ended without a complete result", "error", r.mask.text(res.err.Error()))
	if ae, ok := errors.AsType[*artifactsError](res.err); ok && ctx.Err() == nil {
		return r.failure(ae.error)
	}
	if unreachable {
		return job.Outcome{Status: job.Error, Explanation: explainUnreachable}
	}
	if ctx.Err() != nil {
		o := interrupted(ctx, job.Outcome{})
		if readCtx.Err() != nil && o.Status == job.Canceled {
			o.Explanation = explainUnended
		}
		return o
	}
	o := job.Outcome{Status: job.Error, Explanation: explainNoResult}
	if st, err := work.Status(readCtx); err == nil && st.Detail != "" {
		o.Explanation += " " + r.mask.text(st.Detail)
	}
	return o
}

// watchNode 在 node 連續無法連線超過 limits.unreachable 時關閉 lost。
func (r *run) watchNode(node string) (lost <-chan struct{}, stop func()) {
	ch, done := make(chan struct{}), make(chan struct{})
	go func() {
		t := time.NewTicker(r.limits.check)
		defer t.Stop()
		reached := time.Now()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			if slices.Contains(r.Reachable(), node) {
				reached = time.Now()
			} else if time.Since(reached) >= r.limits.unreachable {
				close(ch)
				return
			}
		}
	}()
	return ch, func() { close(done) }
}

// artifactsError 是 Prepared.Artifacts 的錯誤，此時結果本身是完整的。
type artifactsError struct{ error }

func (e *artifactsError) Unwrap() error { return e.error }

// process 讀取結果。jobCtx 在工作被取消或 worker 停止時取消，這時 ctx 還會繼續一段時間，讀完已經產生的結果。
func (r *run) process(ctx, jobCtx context.Context, work executor.Work) (runner.Result, error) {
	stream, err := work.Results(ctx)
	if err != nil {
		return runner.Result{}, err
	}
	defer func() { _ = stream.Close() }()
	last, received := "", false
	h := runner.Handler{Event: func(e runner.Event) error { return r.events.add(ctx, e) }, Status: func(st runner.Status) error {
		last = st.Status
		if st.Status != "starting" {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, dbTimeout) // 不能擋住結果的讀取
		defer cancel()
		err := job.SetRuntime(ctx, r.Conn, r.id, r.workerID, job.Runtime{
			Args: r.mask.args(st.Command), Cwd: r.mask.text(st.Cwd), Env: r.mask.env(st.Env),
		})
		if err != nil {
			// 只是顯示用的資料，不影響執行。
			r.logger.WarnContext(ctx, "save job command", "error", err)
		}
		return nil
	}}
	if r.artifacts != nil {
		h.Artifacts = func(zr *zip.Reader) error {
			if last != "successful" {
				return nil
			}
			if err := r.artifacts(jobCtx, zr); err != nil {
				return &artifactsError{err}
			}
			received = true
			return nil
		}
	}
	res, err := runner.Process(stream, h)
	if err == nil && r.artifacts != nil && res.Status.Status == "successful" && !received {
		err = errors.New("the execution node reported success without returning the artifacts")
	}
	return res, err
}

// outcome 把 ansible-runner 回報的結果轉成工作的結果。取消與結束同時發生時，以回報的結果為準。
func (r *run) outcome(ctx context.Context, res runner.Result) job.Outcome {
	o := job.Outcome{Explanation: r.mask.text(res.Status.JobExplanation), Traceback: r.mask.text(res.Status.ResultTraceback)}
	explain := func(s string) {
		if o.Explanation == "" {
			o.Explanation = s
		}
	}
	switch res.Status.Status {
	case "successful":
		o.Status = job.Successful
	case "failed":
		o.Status = job.Failed
	case "timeout":
		o.Status = job.Failed
		explain("Job terminated due to timeout")
	case "canceled":
		if ctx.Err() != nil {
			return interrupted(ctx, o)
		}
		o.Status = job.Failed
		explain(explainSignal)
	default:
		o.Status = job.Error
		explain("Job terminated due to error")
	}
	return o
}

// interrupted 是因為 ctx 取消而中止的結果：使用者取消，或 worker 停止。
func interrupted(ctx context.Context, o job.Outcome) job.Outcome {
	if errors.Is(context.Cause(ctx), errCanceled) {
		o.Status = job.Canceled
		return o
	}
	o.Status, o.Explanation = job.Failed, explainStopped
	return o
}

// finish 寫入結果，資料庫暫時無法使用時重試，登記期間結束之後只再試一段時間；沒有寫入的工作由排程標為失敗。
func (r *run) finish(ctx context.Context, o job.Outcome) error {
	base, giveUp := context.WithCancel(context.WithoutCancel(ctx))
	defer giveUp()
	defer r.afterEnd(2*r.limits.stop, giveUp)()
	save := r.save
	if o.Status != job.Successful {
		save = nil
	}
	for {
		tryCtx, cancel := context.WithTimeout(base, dbTimeout)
		err := job.Finish(tryCtx, r.Conn, r.id, r.workerID, o, save)
		cancel()
		if err == nil || errors.Is(err, job.ErrState) {
			return err
		}
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && save != nil && !retryable(pgErr.Code) {
			// 資料庫不接受成果的內容，重試也不會成功。
			r.logger.ErrorContext(ctx, "the database rejected the result of the job", "code", pgErr.Code, "constraint", pgErr.ConstraintName)
			o, save = job.Outcome{Status: job.Error, Explanation: explainInternal}, nil
			continue
		}
		r.logger.WarnContext(ctx, "save job result", "error", err)
		select {
		case <-base.Done():
			return err
		case <-time.After(r.limits.retry):
		}
	}
}

// release 釋放執行端的資源，確認之後刪除登記；沒有確認時交給 Sweeper。
func (r *run) release(ctx context.Context, work executor.Work) {
	base := context.WithoutCancel(ctx)
	released := !r.submitted
	if work != nil {
		relCtx, cancel := context.WithTimeout(base, r.limits.release)
		defer cancel()
		defer r.afterEnd(3*r.limits.stop, cancel)()
		err := work.Release(relCtx)
		released = err == nil
		if err != nil {
			r.logger.WarnContext(ctx, "release work; the leader will clean it up", "unit_id", r.unitID, "error", err)
		}
	}
	q := db.New(r.Conn)
	update := q.AbandonWorkUnit
	if released {
		update = q.DeleteWorkUnit
	}
	for {
		dbCtx, cancel := context.WithTimeout(base, dbTimeout)
		err := update(dbCtx, r.unitID)
		cancel()
		if err == nil {
			return
		}
		r.logger.WarnContext(ctx, "update work unit", "unit_id", r.unitID, "error", err)
		select {
		case <-r.ended:
			return // 登記期間結束之後，Sweeper 也會處理還屬於這個 worker 的
		case <-time.After(r.limits.retry):
		}
	}
}
