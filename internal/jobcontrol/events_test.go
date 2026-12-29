package jobcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/query"
)

func event(counter int, name, stdout, data string) string {
	b, _ := json.Marshal(stdout)
	return fmt.Sprintf(`{"uuid": "u%[1]d", "counter": %[1]d, "event": %[2]q, "stdout": %[3]s, "start_line": %[1]d, "end_line": %[4]d,
		"created": "2026-12-06T02:58:04.661877", "event_data": %[5]s}`, counter, name, b, counter+1, data)
}

// oneLine 讓 event 的結果成為串流中的一行。
func oneLine(lines ...string) []string {
	for i := range lines {
		lines[i] = strings.ReplaceAll(strings.ReplaceAll(lines[i], "\n", " "), "\t", "")
	}
	return lines
}

func (e *env) events(id int64) []job.Event {
	e.t.Helper()
	j, err := job.Get(e.t.Context(), e.pool, id)
	must(e.t, err)
	q := query.New(job.EventSchema(j.Type))
	q.And(job.EventsOf(j))
	es, err := job.ListEvents(e.t.Context(), e.pool, q, job.EventOptions{Full: true}, -1, 0)
	must(e.t, err)
	return es
}

func TestEvents(t *testing.T) {
	ex := newFake()
	e := startSession(t, ex, handlerFunc(prepared))
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	w.send(oneLine(status("running"),
		event(1, "playbook_on_play_start", "PLAY hunter2 \x1b[KaHVudGVyMg==\x1b[12D\x1b[K", `{"play": "deploy hunter2"}`),
		event(2, "runner_on_ok", "ok: https://u:pw@example.com", `{"host": "h", "res": {"token hunter2": ["x-hunter2"], "changed": true}}`))...)
	// 執行中就看得到。
	for deadline := time.Now().Add(testTimeout); len(e.events(id)) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("events are not visible while the job is running")
		}
	}
	w.send(oneLine(event(3, "playbook_on_stats", "", `{"ok": {"h": 1}}`), event(4, "verbose", "a\x00b", `null`), status("successful"), eof)...)
	j := e.wait(id, done)
	got := e.events(id) // 結束時已經全部寫入
	if len(got) != 4 || j.Status != job.Successful || string(j.HostStatusCounts) != `{"ok": 1}` {
		t.Fatalf("job = %+v, events = %+v", j, got)
	}
	if got[0].Stdout != "PLAY "+masked+" " || got[0].Play != "deploy "+masked || got[1].Stdout != "ok: https://u:"+masked+"@example.com" {
		t.Errorf("events = %+v", got[:2])
	}
	if d := string(got[1].Data); strings.Contains(d, "hunter2") || !strings.Contains(d, `"token `+masked+`":["x-`+masked+`"]`) || !got[1].Changed {
		t.Errorf("event data = %s", d)
	}
	if got[3].Stdout != "ab" || !got[3].Created.Equal(time.Date(2026, 12, 6, 2, 58, 4, 661877000, time.UTC)) {
		t.Errorf("event = %+v", got[3])
	}
}

// 結束時，還沒寫入的大量事件要全部寫完。
func TestManyEvents(t *testing.T) {
	ex := newFake()
	e := startSession(t, ex, handlerFunc(prepared))
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	const n = 3*batchEvents + 7
	lines := make([]string, n, n+2)
	for i := range n {
		lines[i] = event(i+1, "verbose", "x", `{}`)
	}
	w.send(append(oneLine(lines...), status("successful"), eof)...)
	e.wait(id, done)
	if got := len(e.events(id)); got != n {
		t.Errorf("events = %d, want %d", got, n)
	}
}

// 資料庫不接受其中一個事件時，只丟棄那一個，並告訴使用者。
func TestRejectedEvent(t *testing.T) {
	ex := newFake()
	e := startSession(t, ex, handlerFunc(prepared))
	_, err := e.pool.Exec(t.Context(), "ALTER TABLE job_events ADD CHECK (event <> 'bad')")
	must(t, err)
	id := e.assign(job.TypeJob)
	recv(t, ex.works).send(oneLine(event(1, "verbose", "", "{}"), event(2, "bad", "", "{}"), event(3, "verbose", "", "{}"), status("successful"), eof)...)
	j := e.wait(id, done)
	if got := e.events(id); len(got) != 2 || got[1].Counter != 3 || j.Status != job.Successful || j.Explanation != explainIncomplete {
		t.Errorf("job = %s %q, events = %+v", j.Status, j.Explanation, got)
	}
}

// 資料庫暫時無法寫入事件時重試；一直無法寫入時放棄，不讓工作停在 running。
func TestEventsUnavailable(t *testing.T) {
	ex := newFake()
	limits := timeouts{cancel: time.Second, stop: time.Second, release: time.Second, retry: 20 * time.Millisecond, unreachable: time.Second, check: 10 * time.Millisecond}
	e := startSessionWith(t, ex, handlerFunc(prepared), limits)
	rename := func(from, to string) {
		t.Helper()
		_, err := e.pool.Exec(t.Context(), "ALTER TABLE "+from+" RENAME TO "+to)
		must(t, err)
	}
	send := func() int64 {
		id := e.assign(job.TypeJob)
		recv(t, ex.works).send(oneLine(event(1, "verbose", "", "{}"), status("successful"), eof)...)
		return id
	}
	rename("job_events", "away")
	id := send()
	time.Sleep(200 * time.Millisecond)
	rename("away", "job_events")
	if j := e.wait(id, done); j.Explanation != "" || len(e.events(id)) != 1 {
		t.Errorf("after a short interruption: job = %s, %q", j.Status, j.Explanation)
	}
	rename("job_events", "away")
	if j := e.wait(send(), done); j.Status != job.Successful || j.Explanation != explainIncomplete {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}
}

func TestMaskValue(t *testing.T) {
	m := newMasker([]string{"12345", "1", `q"x`})
	dec := json.NewDecoder(strings.NewReader(`{"ok": {"h": 1}, "pin": 12345, "n": 123456, "s": "q\"x", "l": [null, true]}`))
	dec.UseNumber()
	var v any
	must(t, dec.Decode(&v))
	b, err := json.Marshal(m.value(v))
	must(t, err)
	if want := `{"l":[null,true],"n":123456,"ok":{"h":1},"pin":"` + masked + `","s":"` + masked + `"}`; string(b) != want {
		t.Errorf("got %s, want %s", b, want)
	}
}

func TestMaskEvent(t *testing.T) {
	m := newMasker([]string{"changed", "ok", "4321", "web", "hunter2"})
	dec := json.NewDecoder(strings.NewReader(`{"host": "web", "ok": {"web": 1}, "ignore_errors": true, "n": -4321, "s": "hun\u0000ter2",
		"res": {"changed": true, "msg": "ok"}}`))
	dec.UseNumber()
	var v map[string]any
	must(t, dec.Decode(&v))
	hosts := map[string]int64{"web": 1}
	res := m.event(v, hosts)["res"].(map[string]any)
	if res["changed"] != true || res["msg"] != masked {
		t.Errorf("res = %v", res)
	}
	got := m.event(v, hosts)
	delete(got, "res")
	b, err := json.Marshal(got)
	must(t, err)
	if want := `{"host":"web","ignore_errors":true,"n":"` + masked + `","ok":{"web":1},"s":"` + masked + `"}`; string(b) != want {
		t.Errorf("got %s, want %s", b, want)
	}
	// 不是 inventory 的 host，或型別不對時照常遮蔽。
	got = m.event(map[string]any{
		"host": "hunter2", "ok": map[string]any{"x-hunter2": json.Number("1"), "web": "hunter2"}, "dark": "hunter2", "ignore_errors": "hunter2",
	}, hosts)
	if b, err := json.Marshal(got); err != nil || strings.Contains(string(b), "hunter2") || !strings.Contains(string(b), `"x-`+masked+`":1`) {
		t.Errorf("unexpected values = %s, %v", b, err)
	}
	if got := m.text("a hun\x00ter2 hun\xffter2"); strings.Contains(got, "hunter2") {
		t.Errorf("text = %q", got)
	}
}

func TestEmbeddedData(t *testing.T) {
	const b = "eyJ1dWlkIjogImh1bnRlcjIifQ=="
	for in, want := range map[string]string{
		"a\x1b[K" + b + "\x1b[28D\x1b[Kb":                  "ab",
		"a\x1b[K" + b + "\x1b[28D" + b + "\x1b[28D\x1b[Kb": "ab",
		"a\x1b[K" + b:                                   "a", // 寫到一半被強制結束
		"a\x1b[K" + b[:9]:                               "a",
		"a\x1b[K" + b + "\x1b":                          "a",
		"a\x1b[K" + b + "\x1b[28":                       "a",
		"a\x1b[K" + b + "\x1b[28D" + b[:5]:              "a",
		"a\x1b[K" + b[:9] + "\r\nkilled":                "a\r\nkilled",
		"a\x1b[K" + b + "\x1b[0;31mred":                 "a\x1b[0;31mred",
		"a\x1b[K" + b + "\x1b[28D" + b[:5] + "\nkilled": "a\nkilled",
		"progress\x1b[K done":                           "progress\x1b[K done",
		"progress\x1b[Kdone":                            "progress\x1b[Kdone",
	} {
		if got := embeddedData.ReplaceAllString(in, ""); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}

// failInserts 讓事件的寫入以 code 失敗，空字串時恢復。
func (e *env) failInserts(code string) {
	e.t.Helper()
	body := "RETURN NEW;"
	if code != "" {
		body = "RAISE EXCEPTION 'test' USING ERRCODE = '" + code + "';"
	}
	_, err := e.pool.Exec(e.t.Context(), "CREATE OR REPLACE FUNCTION fail_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN "+body+" END $$")
	must(e.t, err)
}

// failingSession 是可以用 failInserts 讓事件寫入失敗的 Session。
func failingSession(t *testing.T, ex *fakeExecutor, limits timeouts) *env {
	t.Helper()
	e := startSessionWith(t, ex, handlerFunc(prepared), limits)
	e.failInserts("")
	_, err := e.pool.Exec(t.Context(), "CREATE TRIGGER fail BEFORE INSERT ON job_events FOR EACH ROW EXECUTE FUNCTION fail_insert()")
	must(t, err)
	return e
}

// 資料庫無法使用的時間不算在放棄的期限內：恢復之後短暫被拒絕，仍要寫入所有的事件。
func TestEventsAfterOutage(t *testing.T) {
	ex := newFake()
	e := failingSession(t, ex, timeouts{
		cancel: time.Second, stop: time.Second, release: time.Second, retry: 20 * time.Millisecond, unreachable: time.Second, check: 10 * time.Millisecond,
	})
	e.failInserts("57P03") // cannot_connect_now
	id := e.assign(job.TypeJob)
	recv(t, ex.works).send(oneLine(event(1, "verbose", "", "{}"), event(2, "verbose", "", "{}"), status("successful"), eof)...)
	time.Sleep(batchDelay + 1500*time.Millisecond)
	e.failInserts("42501") // insufficient_privilege
	time.Sleep(100 * time.Millisecond)
	e.failInserts("")
	if j := e.wait(id, done); j.Status != job.Successful || j.Explanation != "" || len(e.events(id)) != 2 {
		t.Errorf("job = %s, %q, events = %d", j.Status, j.Explanation, len(e.events(id)))
	}
}

// 事件寫不進去時取消：恢復之後保留已經產生的事件，狀態是 canceled。
func TestCancelWhileEventsBlocked(t *testing.T) {
	ex := newFake()
	asked := make(chan struct{}, 1)
	ex.onCancel = func(w *fakeWork) { w.send(status("canceled"), eof); asked <- struct{}{} }
	e := failingSession(t, ex, timeouts{
		cancel: 5 * time.Second, stop: time.Second, release: time.Second, retry: 20 * time.Millisecond, unreachable: time.Minute, check: time.Second,
	})
	e.failInserts("57P03")
	id := e.assign(job.TypeJob)
	recv(t, ex.works).send(oneLine(event(1, "verbose", "", "{}"))...)
	e.cancel(id)
	recv(t, asked)
	e.failInserts("")
	if j := e.wait(id, done); j.Status != job.Canceled || j.Explanation != "" || len(e.events(id)) != 1 {
		t.Errorf("job = %s, %q, events = %d", j.Status, j.Explanation, len(e.events(id)))
	}
}

// 事件寫不進去時停止：在期限內結束，仍寫入結果並說明事件不完整。
func TestStopWhileEventsBlocked(t *testing.T) {
	ex := newFake()
	ex.onCancel = func(w *fakeWork) { w.send(status("canceled"), eof) }
	e := failingSession(t, ex, timeouts{
		cancel: time.Minute, stop: time.Second, release: time.Minute, retry: 20 * time.Millisecond, unreachable: time.Minute, check: time.Second,
	})
	e.failInserts("57P03")
	id := e.assign(job.TypeJob)
	recv(t, ex.works).send(oneLine(event(1, "verbose", "", "{}"))...)
	begin := time.Now()
	e.stop()
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("stopped after %s", d)
	}
	if j := e.wait(id, done); j.Status != job.Failed || j.Explanation != explainStopped+" "+explainIncomplete {
		t.Errorf("job = %s, %q", j.Status, j.Explanation)
	}
	e.waitUnits(0, 0)
}

// 執行途中被判定失聯之後，不再寫入事件。
func TestLostWhileRunning(t *testing.T) {
	ex := newFake()
	e := startSession(t, ex, handlerFunc(prepared))
	id := e.assign(job.TypeJob)
	w := recv(t, ex.works)
	w.send(oneLine(event(1, "verbose", "", "{}"))...)
	for deadline := time.Now().Add(testTimeout); len(e.events(id)) < 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("event was not saved")
		}
	}
	e.tx(func(ctx context.Context, tx pgx.Tx) error { _, _, err := job.Lost(ctx, tx, e.workerID); return err })
	w.send(oneLine(event(2, "verbose", "", "{}"), status("successful"), eof)...)
	e.waitReleased(w)
	if j := e.wait(id, done); j.Status != job.Failed || j.Explanation != job.LostExplanation || len(e.events(id)) != 1 {
		t.Errorf("job = %s, %q, events = %d", j.Status, j.Explanation, len(e.events(id)))
	}
}

// waitReleased 等到執行端的資源已經釋放，也就是結果已經處理完。
func (e *env) waitReleased(w *fakeWork) {
	e.t.Helper()
	for deadline := time.Now().Add(testTimeout); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		w.mu.Lock()
		released := w.released
		w.mu.Unlock()
		if released {
			return
		}
	}
	e.t.Fatal("work was not released")
}

// 無法轉換的事件不影響其他事件，並附加在原本的說明之後。
func TestInvalidEvent(t *testing.T) {
	ex := newFake()
	e := startSession(t, ex, handlerFunc(prepared))
	id := e.assign(job.TypeJob)
	recv(t, ex.works).send(oneLine(`{"uuid": "u", "counter": 1, "event": "verbose", "stdout": "", "verbosity": "x"}`,
		event(2, "verbose", "", "{}"), status("timeout"), eof)...)
	j := e.wait(id, done)
	if want := "Job terminated due to timeout " + explainIncomplete; j.Explanation != want || len(e.events(id)) != 1 {
		t.Errorf("explanation = %q, want %q; events = %d", j.Explanation, want, len(e.events(id)))
	}
}
