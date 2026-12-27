package jobcontrol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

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
	es, err := job.ListEvents(e.t.Context(), e.pool, q, -1, 0)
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
