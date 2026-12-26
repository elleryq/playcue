package receptor

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
)

// 對實際的 receptor mesh 的整合測試，環境見 deploy/compose/README.md：
//
//	PLAYCUE_TEST_RECEPTOR_PEER   要連線的 peer，例如 localhost:27199
//	PLAYCUE_TEST_RECEPTOR_CERTS  gen-certs.sh 產生的目錄（ca.crt、playcue-test.crt／.key、work_private.pem）
//	PLAYCUE_TEST_EE_IMAGE        執行節點以 podman 執行的 EE，預設 quay.io/ansible/awx-ee:latest
//
// awx-ee 的版本 tag 停在 24.6.1，之後只持續發布 latest，因此預設不固定版本；
// 需要固定時，以 PLAYCUE_TEST_EE_IMAGE 指定 digest。
//
// 本測試以 node ID playcue-test（可以用 PLAYCUE_TEST_RECEPTOR_NODE_ID 指定，不能與執行中的節點相同）加入 mesh，把工作送到執行節點 exec 的
// ansible-runner work type。未設定 PLAYCUE_TEST_RECEPTOR_PEER 時略過。
const (
	meshNodeID   = "playcue-test"
	meshTarget   = "exec"
	meshWorkType = "ansible-runner"
	defaultEE    = "quay.io/ansible/awx-ee:latest"
)

var meshPDD = fstest.MapFS{
	"project/hello.yml": {Mode: 0o644, Data: []byte(`- hosts: all
  gather_facts: false
  tasks:
    - ansible.builtin.debug:
        msg: "hello from {{ lookup('ansible.builtin.pipe', 'pwd') }}"
`)},
	"project/fail.yml": {Mode: 0o644, Data: []byte(`- hosts: all
  gather_facts: false
  tasks:
    - ansible.builtin.fail:
        msg: failed on purpose
`)},
	"project/slow.yml": {Mode: 0o644, Data: []byte(`- hosts: all
  gather_facts: false
  tasks:
    - ansible.builtin.debug:
        msg: started
    - ansible.builtin.pause:
        seconds: 120
`)},
	"inventory/hosts": {Mode: 0o644, Data: []byte("localhost ansible_connection=local ansible_python_interpreter=auto_silent\n")},
}

func meshConfig(t *testing.T) Config {
	t.Helper()
	peer := os.Getenv("PLAYCUE_TEST_RECEPTOR_PEER")
	if peer == "" {
		t.Skip("PLAYCUE_TEST_RECEPTOR_PEER is not set; skipping test against a receptor mesh")
	}
	certs := os.Getenv("PLAYCUE_TEST_RECEPTOR_CERTS")
	if certs == "" {
		t.Fatal("PLAYCUE_TEST_RECEPTOR_CERTS is required with PLAYCUE_TEST_RECEPTOR_PEER")
	}
	node := cmp.Or(os.Getenv("PLAYCUE_TEST_RECEPTOR_NODE_ID"), meshNodeID)
	return Config{
		NodeID:     node,
		Peers:      []string{peer},
		CACert:     filepath.Join(certs, "ca.crt"),
		Cert:       filepath.Join(certs, node+".crt"),
		Key:        filepath.Join(certs, node+".key"),
		SigningKey: filepath.Join(certs, "work_private.pem"),
		DataDir:    t.TempDir(),
	}
}

func meshExecutor(t *testing.T, cfg Config) (*Node, *Executor) {
	t.Helper()
	n := startNode(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := n.WaitRoute(ctx, meshTarget); err != nil {
		t.Fatalf("no route to %s: %v", meshTarget, err)
	}
	e, err := n.Executor(Target{Node: meshTarget, WorkType: meshWorkType})
	if err != nil {
		t.Fatal(err)
	}
	return n, e
}

// eeJob 讓執行節點上的 ansible-runner 以 podman 在 EE 中執行 playbook，
// 參數與 AWX 送給執行節點的相同：執行節點以 rootless podman 執行，EE 中的
// root 對應到執行節點的服務使用者，才能寫入掛載的 private data dir。
func eeJob(ident, playbook string) runner.Job {
	image := os.Getenv("PLAYCUE_TEST_EE_IMAGE")
	if image == "" {
		image = defaultEE
	}
	return runner.Job{
		Kwargs: map[string]any{
			"ident":                        ident,
			"playbook":                     playbook,
			"process_isolation":            true,
			"process_isolation_executable": "podman",
			"container_image":              image,
			"container_options":            []string{"--user=root"},
		},
		PrivateDataDir: meshPDD,
	}
}

// 同一個行程只能有一個 mesh 節點，因此各情境共用一個節點；最後一個情境
// 會以同一個 data dir 重新建立節點。
func TestMesh(t *testing.T) {
	cfg := meshConfig(t)
	n, e := meshExecutor(t, cfg)
	t.Run("successful", func(t *testing.T) { testMeshSuccessful(t, e) })
	t.Run("watch", func(t *testing.T) {
		reachable := n.Watch([]string{"nosuchnode", meshTarget})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := poll(ctx, pollInterval, func() (bool, error) { return slices.Equal(reachable(), []string{meshTarget}), nil }); err != nil {
			t.Errorf("reachable = %v, %v", reachable(), err)
		}
	})
	t.Run("failed playbook", func(t *testing.T) { testMeshFailed(t, e) })
	t.Run("cancel", func(t *testing.T) { testMeshCancel(t, e) })
	t.Run("abandoned", func(t *testing.T) { testMeshAbandoned(t, n, e) })
	t.Run("unconfirmed release", func(t *testing.T) { testMeshUnconfirmed(t, n, e) })
	t.Run("remote unit gone", func(t *testing.T) { testMeshRemoteGone(t, cfg, n, e) })
}

func submitMesh(t *testing.T, e *Executor, job runner.Job) *work {
	t.Helper()
	// 第一次執行時，執行節點要先下載 EE 映像檔，但那發生在 Submit 之後。
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	w, err := e.Submit(ctx, executor.NewID(1), job)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := w.Release(ctx); err != nil {
			t.Errorf("release: %v", err)
		}
	})
	return w.(*work)
}

func processMesh(t *testing.T, w executor.Work, h runner.Handler) (runner.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	r, err := w.Results(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	return runner.Process(r, h)
}

func waitState(t *testing.T, w executor.Work) executor.Status {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var st executor.Status
	err := poll(ctx, pollInterval, func() (bool, error) {
		var err error
		st, err = w.Status(ctx)
		return st.State.Done(), err
	})
	if err != nil {
		t.Fatalf("waiting for unit to finish: %v (last %+v)", err, st)
	}
	return st
}

func testMeshSuccessful(t *testing.T, e *Executor) {
	w := submitMesh(t, e, eeJob("mesh-ok", "hello.yml"))
	var stdout strings.Builder
	events := 0
	res, err := processMesh(t, w, runner.Handler{Event: func(ev runner.Event) error {
		events++
		stdout.WriteString(ev.Stdout)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status.Status != "successful" || res.RC == nil || *res.RC != 0 {
		t.Fatalf("result = %+v, rc %v\n%s", res.Status, res.RC, stdout.String())
	}
	// 在 EE 中執行時，private data dir 掛載在 /runner。
	if !strings.Contains(stdout.String(), "hello from /runner/project") {
		t.Errorf("playbook did not run in the EE:\n%s", stdout.String())
	}
	if st := waitState(t, w); st.State != executor.Succeeded {
		t.Errorf("state = %+v", st)
	}

	// 結果可以從頭重讀。
	again := 0
	if _, err := processMesh(t, w, runner.Handler{Event: func(runner.Event) error { again++; return nil }}); err != nil {
		t.Fatal(err)
	}
	if again != events {
		t.Errorf("re-read %d events, want %d", again, events)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := w.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unit dir still exists after release: %v", err)
	}
	if _, err := w.Status(ctx); !errors.Is(err, executor.ErrReleased) {
		t.Errorf("Status after release = %v, want ErrReleased", err)
	}
}

func testMeshFailed(t *testing.T, e *Executor) {
	w := submitMesh(t, e, eeJob("mesh-fail", "fail.yml"))
	res, err := processMesh(t, w, runner.Handler{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status.Status != "failed" || res.RC == nil || *res.RC == 0 {
		t.Errorf("result = %+v, rc %v", res.Status, res.RC)
	}
	waitState(t, w)
}

func testMeshCancel(t *testing.T, e *Executor) {
	w := submitMesh(t, e, eeJob("mesh-cancel", "slow.yml"))
	canceled := false
	res, err := processMesh(t, w, runner.Handler{Event: func(ev runner.Event) error {
		if !canceled && strings.Contains(ev.Stdout, "started") {
			canceled = true
			return w.Cancel(t.Context())
		}
		return nil
	}})
	if !canceled {
		t.Fatalf("playbook ended before it could be canceled: %+v, %v", res.Status, err)
	}
	// 取消後不保證有 eof（ADR 0021），以 unit 的狀態為準。
	t.Logf("result after cancel: status %q, err %v", res.Status.Status, err)
	if st := waitState(t, w); st.State != executor.Canceled {
		t.Errorf("state = %+v, want canceled", st)
	}
	if err := w.Cancel(t.Context()); err != nil {
		t.Errorf("second cancel: %v", err)
	}
}

// 只知道執行節點與 unit ID 的行程可以停止並釋放執行中的 unit；已經不存在時也是成功。
func testMeshAbandoned(t *testing.T, n *Node, e *Executor) {
	w := submitMesh(t, e, eeJob("mesh-abandoned", "slow.yml"))
	started := false
	res, err := processMesh(t, w, runner.Handler{Event: func(ev runner.Event) error {
		if !started && strings.Contains(ev.Stdout, "started") {
			started = true
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			begin := time.Now()
			if err := n.ReleaseAbandoned(ctx, meshTarget, w.id); err != nil {
				t.Errorf("release a running unit: %v", err)
			}
			t.Logf("released a running unit in %s", time.Since(begin))
		}
		return nil
	}})
	if !started {
		t.Fatalf("playbook did not start: %v", err)
	}
	// 執行節點上的 ansible-runner 被中止，它的 unit 已經不在。結果可能來不及送回。
	if err == nil && res.Status.Status != "canceled" {
		t.Errorf("result after release = %+v, want canceled", res.Status)
	}
	t.Logf("result after release: status %q, err %v", res.Status.Status, err)
	if st := waitState(t, w); st.State != executor.Failed || !strings.Contains(st.Detail, "gone") {
		t.Errorf("state after release = %+v", st)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := n.ReleaseAbandoned(ctx, meshTarget, w.id); err != nil {
		t.Errorf("release again: %v", err)
	}
	if err := n.ReleaseAbandoned(ctx, "nosuchnode", w.id); err == nil {
		t.Error("release on an unknown node succeeded")
	}
}

// 執行節點拒絕 release 時，本機的目錄仍會刪除，但 Release 要回傳錯誤，讓呼叫端保留登記（ADR 0048）。
func testMeshUnconfirmed(t *testing.T, n *Node, e *Executor) {
	submitted, err := e.Submit(t.Context(), executor.NewID(1), eeJob("mesh-unconfirmed", "hello.yml"))
	if err != nil {
		t.Fatal(err)
	}
	w := submitted.(*work)
	if _, err := processMesh(t, w, runner.Handler{}); err != nil {
		t.Fatal(err)
	}
	waitState(t, w)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	signingKey := n.w.SigningKey
	n.w.SigningKey = testConfig(t).SigningKey // 執行節點不信任的金鑰
	err = w.Release(ctx)
	n.w.SigningKey = signingKey
	if err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Errorf("release = %v, want an unconfirmed release", err)
	}
	if exists, _ := dirExists(w.dir); exists {
		t.Error("unit dir still exists")
	}
	if err := n.ReleaseAbandoned(ctx, meshTarget, w.id); err != nil {
		t.Error(err)
	}
}

// 執行節點上的 unit 已不存在（例如執行節點重建）時，Release 仍要刪除本機
// 的 unit 目錄。做法：關閉節點後，把本機的 unit 目錄複製一份（另一個本機
// unit ID，指向同一個 remote unit），以同一個 data dir 重新建立節點；先
// release 原本的 unit，再 release 複本時，執行節點上的 unit 已經不存在。
func testMeshRemoteGone(t *testing.T, cfg Config, n *Node, e *Executor) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	sw, err := e.Submit(ctx, executor.NewID(1), eeJob("mesh-gone", "hello.yml"))
	if err != nil {
		t.Fatal(err)
	}
	w := sw.(*work)
	if _, err := processMesh(t, w, runner.Handler{}); err != nil {
		t.Fatal(err)
	}
	waitState(t, w)
	if err := n.Close(ctx); err != nil {
		t.Fatal(err)
	}
	copyDir := filepath.Join(filepath.Dir(w.dir), "gonecopy0001")
	if err := os.CopyFS(copyDir, os.DirFS(w.dir)); err != nil {
		t.Fatal(err)
	}

	n2, _ := meshExecutor(t, cfg)
	if err := (&work{n: n2, id: w.id, dir: w.dir}).Release(ctx); err != nil {
		t.Fatalf("release: %v", err)
	}
	gone := &work{n: n2, id: filepath.Base(copyDir), dir: copyDir}
	if err := gone.Release(ctx); err != nil {
		t.Fatalf("release after the remote unit is gone: %v", err)
	}
	for _, dir := range []string{w.dir, copyDir} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists after release: %v", dir, err)
		}
	}
}
