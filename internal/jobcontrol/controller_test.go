package jobcontrol

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/bus"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

const testTimeout = 20 * time.Second

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// fakeExecutor 是由測試控制輸出的執行器。
type fakeExecutor struct {
	submitErr, releaseErr error
	// onCancel 是收到 Cancel 時的行為，nil 時不理會。
	onCancel func(w *fakeWork)
	works    chan *fakeWork
}

func newFake() *fakeExecutor { return &fakeExecutor{works: make(chan *fakeWork, 10)} }

func (e *fakeExecutor) Submit(_ context.Context, id string, _ runner.Job) (executor.Work, error) {
	if e.submitErr != nil {
		return nil, e.submitErr
	}
	r, w := io.Pipe()
	work := &fakeWork{ex: e, id: id, r: r, w: w}
	e.works <- work
	return work, nil
}

type fakeWork struct {
	ex *fakeExecutor
	id string
	r  *io.PipeReader
	w  *io.PipeWriter

	mu       sync.Mutex
	released bool
}

func (w *fakeWork) send(lines ...string) { _, _ = io.WriteString(w.w, strings.Join(lines, "\n")+"\n") }

func (w *fakeWork) ID() string { return w.id }
func (w *fakeWork) Results(ctx context.Context) (io.ReadCloser, error) {
	context.AfterFunc(ctx, func() { _ = w.w.CloseWithError(ctx.Err()) })
	return w.r, nil
}

func (w *fakeWork) Status(context.Context) (executor.Status, error) {
	return executor.Status{State: executor.Failed, Detail: "exit status 3 hunter2"}, nil
}

func (w *fakeWork) Cancel(context.Context) error {
	if w.ex.onCancel != nil {
		go w.ex.onCancel(w)
	}
	return nil
}

func (w *fakeWork) Release(context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.released = true
	return w.ex.releaseErr
}

const eof = `{"eof": true}`

func status(s string) string { return `{"status": "` + s + `"}` }

type handlerFunc func(ctx context.Context, j job.Job) (*Prepared, error)

func (f handlerFunc) Prepare(ctx context.Context, j job.Job, _ func(string)) (*Prepared, error) {
	return f(ctx, j)
}

func prepared(context.Context, job.Job) (*Prepared, error) {
	return &Prepared{Job: runner.Job{PrivateDataDir: fstest.MapFS{}}, Secrets: []string{"hunter2"}}, nil
}

// env 是一個執行中的 Session。
type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	workerID int64
	stop     func()
	nodes    atomic.Pointer[[]string] // 目前連得到的執行節點
}

func startSession(t *testing.T, ex executor.Executor, h Handler) *env {
	t.Helper()
	return startSessionWith(t, ex, h, timeouts{cancel: time.Second, stop: time.Second, release: 5 * time.Second, retry: 20 * time.Millisecond, unreachable: 200 * time.Millisecond, check: 10 * time.Millisecond})
}

func startSessionWith(t *testing.T, ex executor.Executor, h Handler, limits timeouts) *env {
	t.Helper()
	pool := migrated.NewPool(t)
	e := &env{t: t, pool: pool}
	e.nodes.Store(&[]string{"exec"})
	must(t, pool.QueryRow(t.Context(), "INSERT INTO workers (name) VALUES ('w') RETURNING id").Scan(&e.workerID))
	b := bus.New(pool, slog.New(slog.DiscardHandler))
	c := &Controller{
		Conn: pool, Logger: slog.New(slog.DiscardHandler), Wake: b.Subscribe(job.ChannelWorker), Interval: time.Hour,
		Executor: func(node string) (executor.Executor, error) {
			if node != "exec" {
				t.Errorf("execution node = %q", node)
			}
			return ex, nil
		},
		Reachable: func() []string { return *e.nodes.Load() },
		Handlers:  map[job.Type]Handler{job.TypeJob: h},
		timeouts:  &limits,
	}
	ctx, cancel := context.WithCancel(context.Background())
	busCtx, stopBus := context.WithCancel(context.Background())
	var wg, busWG sync.WaitGroup
	busWG.Go(func() { b.Run(busCtx) })
	wg.Go(func() { c.Session(ctx, e.workerID) })
	e.stop = func() { cancel(); wg.Wait(); stopBus(); busWG.Wait() }
	t.Cleanup(e.stop)
	return e
}

func (e *env) tx(f func(ctx context.Context, tx pgx.Tx) error) {
	e.t.Helper()
	must(e.t, pgx.BeginFunc(e.t.Context(), e.pool, func(tx pgx.Tx) error { return f(e.t.Context(), tx) }))
}

func (e *env) assign(typ job.Type) int64 { return e.assignNamed(typ, "j") }

func (e *env) assignNamed(typ job.Type, name string) (id int64) {
	e.t.Helper()
	e.tx(func(ctx context.Context, tx pgx.Tx) error {
		j, err := job.Create(ctx, tx, nil, job.Params{Type: typ, Name: name})
		if err != nil {
			return err
		}
		id = j.ID
		return errors.Join(job.Start(ctx, tx, id), job.Assign(ctx, tx, j, "exec", e.workerID, "w"))
	})
	return id
}

func (e *env) cancel(id int64) {
	e.t.Helper()
	e.tx(func(ctx context.Context, tx pgx.Tx) error { _, err := job.Cancel(ctx, tx, id); return err })
}

func (e *env) wait(id int64, ok func(job.Job) bool) job.Job {
	e.t.Helper()
	return e.waitFor(id, testTimeout, ok)
}

func (e *env) waitFor(id int64, limit time.Duration, ok func(job.Job) bool) job.Job {
	e.t.Helper()
	for deadline := time.Now().Add(limit); ; time.Sleep(5 * time.Millisecond) {
		j, err := job.Get(e.t.Context(), e.pool, id)
		must(e.t, err)
		if ok(j) {
			return j
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for job: %+v", j)
		}
	}
}

func done(j job.Job) bool { return j.Status.Done() }

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

// waitUnits 等到登記的工作剩下 total 個，其中 abandoned 個等待清除。
func (e *env) waitUnits(total, abandoned int) {
	e.t.Helper()
	var n, a int
	for deadline := time.Now().Add(testTimeout); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		must(e.t, e.pool.QueryRow(e.t.Context(), "SELECT count(*), count(*) FILTER (WHERE worker_id IS NULL) FROM work_units").Scan(&n, &a))
		if n == total && a == abandoned {
			return
		}
	}
	e.t.Fatalf("work units = %d (%d abandoned), want %d (%d)", n, a, total, abandoned)
}

func TestRunSuccessful(t *testing.T) {
	ex := newFake()
	closed := make(chan struct{}, 1)
	e := startSession(t, ex, handlerFunc(func(ctx context.Context, j job.Job) (*Prepared, error) {
		p, err := prepared(ctx, j)
		p.Close = func() error { closed <- struct{}{}; return nil }
		return p, err
	}))
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	recv(t, closed)
	j := e.wait(id, func(j job.Job) bool { return j.Status == job.Running })
	if j.WorkUnitID != w.id {
		t.Errorf("work unit id = %q, want %q", j.WorkUnitID, w.id)
	}
	w.send(`{"status": "starting", "command": ["ansible-playbook", "-e", "p=hunter2"], "env": {"MY_TOKEN": "x", "HOME": "/hunter2", "ANSIBLE_HOST_KEY_CHECKING": "False"}, "cwd": "/runner/project"}`,
		status("running"), status("successful"), eof)
	j = e.wait(id, done)
	if j.Status != job.Successful || j.Args != `["ansible-playbook","-e","p=**********"]` || j.Cwd != "/runner/project" || j.Explanation != "" {
		t.Errorf("job = %+v", j)
	}
	var got map[string]string
	must(t, json.Unmarshal(j.Env, &got))
	if got["MY_TOKEN"] != masked || got["HOME"] != "/"+masked || got["ANSIBLE_HOST_KEY_CHECKING"] != "False" {
		t.Errorf("env = %v", got)
	}
	e.waitUnits(0, 0)
	if !w.released {
		t.Error("work was not released")
	}
}

func TestRunResults(t *testing.T) {
	ex := newFake()
	e := startSession(t, ex, handlerFunc(prepared))
	for name, tt := range map[string]struct {
		lines       []string
		status      job.Status
		explanation string
	}{
		"failed":      {[]string{status("failed"), eof}, job.Failed, ""},
		"timeout":     {[]string{status("timeout"), eof}, job.Failed, "Job terminated due to timeout"},
		"error":       {[]string{`{"status": "error", "job_explanation": "bad hunter2"}`, eof}, job.Error, "bad " + masked},
		"no reason":   {[]string{status("error"), eof}, job.Error, "Job terminated due to error"},
		"signal":      {[]string{status("canceled"), eof}, job.Failed, explainSignal},
		"interrupted": {[]string{status("running")}, job.Error, explainNoResult + " exit status 3 " + masked},
	} {
		t.Run(name, func(t *testing.T) {
			id := e.assign(job.TypeJob)
			w := recv(t, ex.works)
			w.send(tt.lines...)
			_ = w.w.Close()
			if j := e.wait(id, done); j.Status != tt.status || j.Explanation != tt.explanation {
				t.Errorf("job = %s, %q", j.Status, j.Explanation)
			}
		})
	}
}

func TestRunNotStarted(t *testing.T) {
	for name, tt := range map[string]struct {
		typ         job.Type
		submitErr   error
		handler     handlerFunc
		explanation string
		units       int // 等待清除的工作
	}{
		"unsupported type": {job.TypeAdHocCommand, nil, prepared, "Jobs of type ad_hoc_command are not supported.", 0},
		"failure": {job.TypeJob, nil, func(context.Context, job.Job) (*Prepared, error) {
			return nil, &Failure{Explanation: "No project.", Err: errors.New("detail")}
		}, "No project.", 0},
		"internal error": {job.TypeJob, nil, func(context.Context, job.Job) (*Prepared, error) {
			return nil, errors.New("internal detail")
		}, explainInternal, 0},
		// 不知道執行端有沒有收到，要清除。
		"submit": {job.TypeJob, errors.New("no route"), prepared, "The job could not be sent to execution node exec.", 1},
	} {
		t.Run(name, func(t *testing.T) {
			ex := newFake()
			ex.submitErr = tt.submitErr
			e := startSession(t, ex, tt.handler)
			if j := e.wait(e.assign(tt.typ), done); j.Status != job.Error || j.Explanation != tt.explanation {
				t.Errorf("job = %s, %q", j.Status, j.Explanation)
			}
			e.waitUnits(tt.units, tt.units)
		})
	}
}

func TestCancelRunning(t *testing.T) {
	for name, tt := range map[string]struct {
		onCancel    func(*fakeWork)
		status      job.Status
		explanation string
	}{
		"reported":        {func(w *fakeWork) { w.send(status("canceled"), eof) }, job.Canceled, ""},
		"without eof":     {func(w *fakeWork) { _ = w.w.Close() }, job.Canceled, ""},
		"finished first":  {func(w *fakeWork) { w.send(status("successful"), eof) }, job.Successful, ""},
		"does not finish": {nil, job.Canceled, explainUnended},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ex := newFake()
			ex.onCancel = tt.onCancel
			e := startSession(t, ex, handlerFunc(prepared))
			id := e.assign(job.TypeJob)
			recv(t, ex.works)
			e.cancel(id)
			if j := e.wait(id, done); j.Status != tt.status || j.Explanation != tt.explanation {
				t.Errorf("job = %s, %q", j.Status, j.Explanation)
			}
			e.waitUnits(0, 0)
		})
	}
}

// 準備期間取消時不送出。
func TestCancelWhilePreparing(t *testing.T) {
	ex := newFake()
	preparing := make(chan struct{}, 1)
	e := startSession(t, ex, handlerFunc(func(ctx context.Context, _ job.Job) (*Prepared, error) {
		preparing <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}))
	id := e.assign(job.TypeJob)
	recv(t, preparing)
	e.cancel(id)
	if j := e.wait(id, done); j.Status != job.Canceled {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}
	e.waitUnits(0, 0)
	if len(ex.works) != 0 {
		t.Error("canceled job was submitted")
	}
}

// 停止時中止執行中的工作並標為失敗，還沒開始的退回排程，不再接受工作。
func TestStop(t *testing.T) {
	ex := newFake()
	ex.onCancel = func(w *fakeWork) { w.send(status("canceled"), eof) }
	e := startSession(t, ex, handlerFunc(prepared))
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	e.waitNodes("exec")
	e.stop()
	if j := e.wait(id, done); j.Status != job.Failed || j.Explanation != explainStopped {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}
	e.waitUnits(0, 0)
	if !w.released {
		t.Error("work was not released")
	}
	e.waitNodes()
}

// 已被判定失聯時，結果不會覆蓋負責者寫入的狀態；沒有釋放的工作留給 Sweeper。
func TestLostWorkerDoesNotOverwrite(t *testing.T) {
	ex := newFake()
	ex.releaseErr = errors.New("unreachable")
	e := startSession(t, ex, handlerFunc(prepared))
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	e.tx(func(ctx context.Context, tx pgx.Tx) error { _, _, err := job.Lost(ctx, tx, e.workerID); return err })
	w.send(status("successful"), eof)
	e.waitUnits(1, 1)
	if j := e.wait(id, done); j.Status != job.Failed || j.Explanation != job.LostExplanation {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}

	// 清除失敗時保留登記，之後再試。
	fail := errors.New("no route")
	var got []string
	s := &Sweeper{Conn: e.pool, Logger: slog.New(slog.DiscardHandler), Release: func(_ context.Context, node, unit string) error {
		got = append(got, node+"/"+unit)
		return fail
	}}
	must(t, s.sweep(t.Context()))
	e.waitUnits(1, 1)
	fail = nil
	must(t, s.sweep(t.Context()))
	e.waitUnits(0, 0)
	if want := "exec/" + w.id; len(got) != 2 || got[1] != want {
		t.Errorf("released = %v, want %s twice", got, want)
	}
}

// waitNodes 等到 worker 登記的執行節點是 want。
func (e *env) waitNodes(want ...string) {
	e.t.Helper()
	var got []string
	for deadline := time.Now().Add(testTimeout); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		must(e.t, e.pool.QueryRow(e.t.Context(), "SELECT execution_nodes FROM workers WHERE id = $1", e.workerID).Scan(&got))
		if slices.Equal(got, want) {
			return
		}
	}
	e.t.Fatalf("execution nodes = %v, want %v", got, want)
}

// 使用者取消之後才停止時，不等完取消的時限，狀態仍是 canceled。
func TestStopAfterCancel(t *testing.T) {
	ex := newFake()
	asked := make(chan struct{}, 1)
	ex.onCancel = func(*fakeWork) { asked <- struct{}{} }
	e := startSessionWith(t, ex, handlerFunc(prepared), timeouts{
		cancel: time.Minute, stop: 200 * time.Millisecond, release: time.Second, retry: 20 * time.Millisecond, unreachable: time.Minute, check: time.Second,
	})
	id := e.assign(job.TypeJob)
	recv(t, ex.works)
	e.cancel(id)
	recv(t, asked)
	begin := time.Now()
	e.stop()
	if d := time.Since(begin); d > 10*time.Second {
		t.Errorf("stopped after %s", d)
	}
	if j := e.wait(id, done); j.Status != job.Canceled || j.Explanation != explainUnended {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}
}

// 執行節點消失時，執行中的工作以 error 結束，交給 Sweeper 清除；短暫斷線不影響。
func TestNodeLost(t *testing.T) {
	ex := newFake()
	ex.releaseErr = errors.New("not confirmed")
	e := startSession(t, ex, handlerFunc(prepared))
	none, exec := []string{}, []string{"exec"}
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	e.nodes.Store(&none)
	time.Sleep(50 * time.Millisecond)
	e.nodes.Store(&exec)
	time.Sleep(300 * time.Millisecond)
	if j, err := job.Get(t.Context(), e.pool, id); err != nil || j.Status != job.Running {
		t.Errorf("job after a short interruption = %s, %v", j.Status, err)
	}
	w.send(status("successful"), eof)
	e.wait(id, done)

	id = e.assign(job.TypeJob)
	recv(t, ex.works)
	e.nodes.Store(&none)
	if j := e.wait(id, done); j.Status != job.Error || j.Explanation != explainUnreachable {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}
	e.waitUnits(2, 2)
}

// 登記的更新暫時失敗時重試，不必等 worker 結束才清除。
func TestAbandonRetries(t *testing.T) {
	ex := newFake()
	ex.releaseErr = errors.New("not confirmed")
	e := startSession(t, ex, handlerFunc(prepared))
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	e.failUpdates("work_units", func() {
		w.send(status("successful"), eof)
		e.wait(id, done)
		time.Sleep(100 * time.Millisecond)
		e.waitUnits(1, 0)
	})
	e.waitUnits(1, 1)
}

// failUpdates 在執行 f 期間讓 table 的修改都失敗。
func (e *env) failUpdates(table string, f func()) {
	e.t.Helper()
	for _, sql := range []string{
		"CREATE FUNCTION fail_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'write failed'; END $$",
		"CREATE TRIGGER fail_write BEFORE UPDATE ON " + table + " FOR EACH ROW EXECUTE FUNCTION fail_write()",
	} {
		_, err := e.pool.Exec(e.t.Context(), sql)
		must(e.t, err)
	}
	f()
	_, err := e.pool.Exec(e.t.Context(), "DROP TRIGGER fail_write ON "+table)
	must(e.t, err)
}

// 結果暫時寫不進資料庫時重試。
func TestFinishRetries(t *testing.T) {
	ex := newFake()
	e := startSession(t, ex, handlerFunc(prepared))
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	e.failUpdates("unified_jobs", func() {
		w.send(status("successful"), eof)
		time.Sleep(200 * time.Millisecond)
	})
	if j := e.wait(id, done); j.Status != job.Successful {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}
}

// 開始執行的回應遺失時，沒有人在執行的工作要結束，不會一直停在 running。
func TestUnknownRunningJob(t *testing.T) {
	for want, cancel := range map[job.Status]bool{job.Error: false, job.Canceled: true} {
		t.Run(string(want), func(t *testing.T) { testUnknownRunningJob(t, cancel, want) })
	}
}

func testUnknownRunningJob(t *testing.T, cancel bool, want job.Status) {
	ex := newFake()
	e := startSession(t, ex, handlerFunc(prepared))
	var id int64
	e.tx(func(ctx context.Context, tx pgx.Tx) error {
		j, err := job.Create(ctx, tx, nil, job.Params{Type: job.TypeJob, Name: "j"})
		id = j.ID
		if err != nil {
			return err
		}
		if err := errors.Join(job.Start(ctx, tx, id), job.Assign(ctx, tx, j, "exec", e.workerID, "w")); err != nil {
			return err
		}
		_, err = job.Claim(ctx, tx, id, e.workerID, "lostunit")
		if err == nil && cancel {
			_, err = job.Cancel(ctx, tx, id)
		}
		return err
	})
	if j := e.wait(id, done); j.Status != want {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}
	e.waitUnits(1, 1)
}

func TestMasker(t *testing.T) {
	m := newMasker([]string{"", " ", "abc", "abcdef", "-----BEGIN KEY-----\nMIIEpAIBAAKCAQEA1234\n-----END KEY-----\n"})
	for in, want := range map[string]string{
		"x abcdef y":                      "x " + masked + " y",
		"x abc y":                         "x " + masked + " y",
		"line MIIEpAIBAAKCAQEA1234 end":   "line " + masked + " end",
		"git clone https://u:p@w@h/x a@b": "git clone https://u:" + masked + "@h/x a@b",
		"https://host:8080/a@b":           "https://host:8080/a@b",
		"nothing here":                    "nothing here",
	} {
		if got := m.text(in); got != want {
			t.Errorf("text(%q) = %q, want %q", in, got, want)
		}
	}
	// JSON 字串中的寫法（-e 的變數）。
	m = newMasker([]string{`a"b\c<é😀`})
	for _, in := range []string{`{"p": "a\"b\\c<é😀"}`, `{"p": "a\"b\\c\u003cé😀"}`, `{"p": "a\"b\\c<\u00e9\ud83d\ude00"}`} {
		if got := m.text(in); got != `{"p": "`+masked+`"}` {
			t.Errorf("text(%q) = %q", in, got)
		}
	}
	m = newMasker(nil)
	env := m.env(map[string]string{"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "s", "ANSIBLE_NET_PASSWORD": "s", "MY_API": "", "ANSIBLE_FORCE_COLOR": "1"})
	if env["AWS_ACCESS_KEY_ID"] != "id" || env["AWS_SECRET_ACCESS_KEY"] != masked || env["ANSIBLE_NET_PASSWORD"] != masked ||
		env["MY_API"] != "" || env["ANSIBLE_FORCE_COLOR"] != "1" {
		t.Errorf("env = %v", env)
	}
}

// logHandler 在 Prepare 中寫入輸出。
type logHandler func(ctx context.Context, log func(string)) (*Prepared, error)

func (f logHandler) Prepare(ctx context.Context, _ job.Job, log func(string)) (*Prepared, error) {
	return f(ctx, log)
}

func (e *env) stdout(j job.Job) string {
	e.t.Helper()
	var out strings.Builder
	must(e.t, job.ReadStdout(e.t.Context(), e.pool, j, func(s string) error { out.WriteString(s); return nil }))
	return out.String()
}

// save 把描述改成 text，代表工作的成果。
func save(id *int64, text string) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE unified_jobs SET description = $2 WHERE id = $1", *id, text)
		return err
	}
}

// 不需要送出的工作直接結束，輸出與成果都要寫入。
func TestLocalJob(t *testing.T) {
	var id int64
	var closed atomic.Bool
	assigned := make(chan struct{})
	e := startSession(t, newFake(), logHandler(func(_ context.Context, log func(string)) (*Prepared, error) {
		<-assigned
		log("first\nsecond")
		log("third")
		return &Prepared{Local: true, Save: save(&id, "saved"), Close: func() error { closed.Store(true); return nil }}, nil
	}))
	id = e.assign(job.TypeJob)
	close(assigned)
	j := e.wait(id, done)
	if j.Status != job.Successful || j.Description != "saved" || !closed.Load() {
		t.Errorf("job = %s %q, description %q, closed %v", j.Status, j.Explanation, j.Description, closed.Load())
	}
	if out := e.stdout(j); !strings.Contains(out, "first") || !strings.Contains(out, "second") || !strings.Contains(out, "third") {
		t.Errorf("output = %q", out)
	}
	events := e.events(id)
	for i := 1; i < len(events); i++ {
		if events[i].Counter <= events[i-1].Counter || events[i].StartLine != events[i-1].EndLine {
			t.Errorf("events are not continuous: %+v", events)
		}
	}
	e.waitUnits(0, 0)
}

func TestArtifacts(t *testing.T) {
	const zipfile = `{"zipfile": 22}` + "\nUEsFBgAAAAAAAAAAAAAAAAAAAAAAAA==" // 空的 zip
	for name, c := range map[string]struct {
		lines  []string
		err    error
		status job.Status
		saved  bool
		text   string
	}{
		"success":      {[]string{status("successful"), zipfile, eof}, nil, job.Successful, true, ""},
		"failed run":   {[]string{status("failed"), zipfile, eof}, errors.New("must not be called"), job.Failed, false, ""},
		"not returned": {[]string{status("successful"), eof}, nil, job.Error, false, explainNoResult},
		"rejected":     {[]string{status("successful"), zipfile, eof}, &Failure{Explanation: "bad hunter2", Failed: true}, job.Failed, false, "bad " + masked},
		"internal":     {[]string{status("successful"), zipfile, eof}, errors.New("disk"), job.Error, false, explainInternal},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ex := newFake()
			var id int64
			var closed atomic.Bool
			assigned := make(chan struct{})
			e := startSession(t, ex, logHandler(func(context.Context, func(string)) (*Prepared, error) {
				<-assigned
				return &Prepared{
					Job: runner.Job{PrivateDataDir: fstest.MapFS{}}, Secrets: []string{"hunter2"}, Save: save(&id, "saved"),
					Artifacts: func(context.Context, *zip.Reader) error {
						if closed.Load() {
							t.Error("the content was closed before the artifacts arrived")
						}
						return c.err
					},
					Close: func() error { closed.Store(true); return nil },
				}, nil
			}))
			id = e.assign(job.TypeJob)
			close(assigned)
			(<-ex.works).send(c.lines...)
			j := e.wait(id, done)
			if j.Status != c.status || (j.Description == "saved") != c.saved || !strings.HasPrefix(j.Explanation, c.text) || !closed.Load() {
				t.Errorf("job = %s %q, description %q, closed %v", j.Status, j.Explanation, j.Description, closed.Load())
			}
		})
	}
}

// 資料庫不接受成果時工作以 error 結束，不會一直重試。
func TestSaveRejected(t *testing.T) {
	e := startSession(t, newFake(), logHandler(func(context.Context, func(string)) (*Prepared, error) {
		return &Prepared{Local: true, Save: func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "INSERT INTO projects (name, organization_id, scm_url) VALUES ('p', 0, 'u')")
			return err
		}}, nil
	}))
	if j := e.wait(e.assign(job.TypeJob), done); j.Status != job.Error || j.Explanation != explainInternal {
		t.Errorf("job = %s %q", j.Status, j.Explanation)
	}
}
