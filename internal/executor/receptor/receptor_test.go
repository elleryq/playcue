package receptor

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ansible/receptor/pkg/workceptor"

	"github.com/elleryq/playcue/internal/executor"
	"github.com/elleryq/playcue/internal/runner"
)

// testConfig 產生自簽的 CA、節點憑證與簽章金鑰，peer 指向沒有在聽的位址。
// 只用於不需要真正 mesh 的測試。
func testConfig(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, filepath.Join(dir, "ca.crt"), "CERTIFICATE", der)
	writePEM(t, filepath.Join(dir, "node.crt"), "CERTIFICATE", der)
	writePEM(t, filepath.Join(dir, "node.key"), "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
	writePEM(t, filepath.Join(dir, "sign.pem"), "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))

	return Config{
		NodeID:     "playcue-test",
		Peers:      []string{closedAddr(t)},
		CACert:     filepath.Join(dir, "ca.crt"),
		Cert:       filepath.Join(dir, "node.crt"),
		Key:        filepath.Join(dir, "node.key"),
		SigningKey: filepath.Join(dir, "sign.pem"),
		DataDir:    filepath.Join(dir, "data"),
	}
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// closedAddr 回傳一個目前沒有在聽的本機位址。
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func startNode(t *testing.T, cfg Config) *Node {
	t.Helper()
	n, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := n.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return n
}

func TestConfigValidate(t *testing.T) {
	_, err := Start(t.Context(), Config{NodeID: "x"})
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"CA certificate", "signing key", "data dir", "peers"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	cfg := testConfig(t)
	cfg.SigningKey = cfg.CACert // 不是私鑰
	if _, err := Start(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "signing key") {
		t.Errorf("err = %v, want signing key error", err)
	}

	cfg = testConfig(t)
	cfg.Peers = []string{"no-port"}
	if _, err := Start(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "no-port") {
		t.Errorf("err = %v, want peer error", err)
	}
}

func TestOneNodePerProcess(t *testing.T) {
	cfg := testConfig(t)
	n := startNode(t, cfg)
	if _, err := Start(t.Context(), testConfig(t)); err == nil {
		t.Fatal("second Start succeeded while the first node is running")
	}
	if err := n.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := n.Err(); err != nil {
		t.Errorf("Err after Close = %v, want nil", err)
	}
	// Close 之後可以再建立。
	startNode(t, testConfig(t))
}

func TestDataDirIsPrivate(t *testing.T) {
	cfg := testConfig(t)
	units := filepath.Join(cfg.DataDir, cfg.NodeID)
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	startNode(t, cfg)
	info, err := os.Stat(units)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("unit dir mode = %v, want 0700", perm)
	}
}

func TestNodeStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	n, err := Start(ctx, testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close(context.Background()) }()
	cancel()
	select {
	case <-n.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("node did not stop")
	}
	if err := n.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("Err = %v, want context.Canceled", err)
	}
}

func TestTargetRequired(t *testing.T) {
	n := startNode(t, testConfig(t))
	if _, err := n.Executor(Target{Node: "exec"}); err == nil {
		t.Error("expected error without work type")
	}
}

// 執行節點連不上時，Submit 等到 ctx 結束，回傳錯誤並清除本機的 unit（含 stdin）。
func TestSubmitUnreachableCleansUp(t *testing.T) {
	cfg := testConfig(t)
	n := startNode(t, cfg)
	e, err := n.Executor(Target{Node: "exec", WorkType: "ansible-runner"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = e.Submit(ctx, executor.NewID(1), runner.Job{
		Kwargs:         map[string]any{"ident": "1", "playbook": "site.yml"},
		PrivateDataDir: fstest.MapFS{"project/site.yml": {Data: []byte("- hosts: all\n")}},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	entries, err := os.ReadDir(filepath.Join(cfg.DataDir, cfg.NodeID))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("units left in data dir: %v", entries)
	}
}

// Transmit 失敗（例如沒有 private data dir）時，不啟動 unit 並清除。
func TestSubmitInvalidJob(t *testing.T) {
	cfg := testConfig(t)
	n := startNode(t, cfg)
	e, err := n.Executor(Target{Node: "exec", WorkType: "ansible-runner"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(t.Context(), executor.NewID(1), runner.Job{}); err == nil {
		t.Fatal("expected error")
	}
	entries, err := os.ReadDir(filepath.Join(cfg.DataDir, cfg.NodeID))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("units left in data dir: %v", entries)
	}
}

func TestState(t *testing.T) {
	for in, want := range map[int]executor.State{
		workceptor.WorkStatePending:   executor.Pending,
		workceptor.WorkStateRunning:   executor.Running,
		workceptor.WorkStateSucceeded: executor.Succeeded,
		workceptor.WorkStateFailed:    executor.Failed,
		workceptor.WorkStateCanceled:  executor.Canceled,
	} {
		if got := state(in); got != want {
			t.Errorf("state(%d) = %v, want %v", in, got, want)
		}
	}
}

// allocWork 在本機配置一個還沒啟動的 remote unit，用於不需要執行節點的
// Release／Results 測試。
func allocWork(t *testing.T, n *Node) *work {
	t.Helper()
	unit, err := n.w.AllocateRemoteUnit("exec", "ansible-runner", "", tlsClientName, "", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &work{n: n, id: unit.ID(), dir: unit.UnitDir()}
}

// Release 與 Close 同時執行：不可 panic 或有 data race，Release 不是完成就是
// 回傳 ErrClosed。
func TestReleaseConcurrentWithClose(t *testing.T) {
	n, err := Start(t.Context(), testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	works := make([]*work, 20)
	for i := range works {
		works[i] = allocWork(t, n)
	}
	errs := make(chan error, len(works))
	var wg sync.WaitGroup
	for _, w := range works {
		wg.Go(func() { errs <- w.Release(t.Context()) })
	}
	if err := n.Close(t.Context()); err != nil {
		t.Errorf("close: %v", err)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, ErrClosed) {
			t.Errorf("release: %v", err)
		}
	}
	// Close 之後的 Release 回傳 ErrClosed，不會卡住。
	if err := allocWorkAfterClose(n).Release(context.Background()); !errors.Is(err, ErrClosed) {
		t.Errorf("release after close = %v, want ErrClosed", err)
	}
}

func allocWorkAfterClose(n *Node) *work { return &work{n: n, id: "x", dir: "/nonexistent"} }

// mesh 節點自行停止後，各方法立即回傳 ErrNodeStopped，不等到逾時。
func TestNodeStoppedUnexpectedly(t *testing.T) {
	n := startNode(t, testConfig(t))
	e, err := n.Executor(Target{Node: "exec", WorkType: "ansible-runner"})
	if err != nil {
		t.Fatal(err)
	}
	pending := allocWork(t, n)
	r, err := pending.Results(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	n.nc.Shutdown() // 模擬 netceptor 自行停止（例如 node ID 重複）
	select {
	case <-n.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("node did not stop")
	}
	if err := n.Err(); !errors.Is(err, ErrNodeStopped) {
		t.Errorf("Err = %v, want ErrNodeStopped", err)
	}

	start := time.Now()
	if _, err := e.Submit(t.Context(), executor.NewID(1), runner.Job{PrivateDataDir: fstest.MapFS{}}); !errors.Is(err, ErrNodeStopped) {
		t.Errorf("Submit = %v, want ErrNodeStopped", err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, ErrNodeStopped) {
		t.Errorf("reading results = %v, want ErrNodeStopped", err)
	}
	if err := pending.Release(context.Background()); !errors.Is(err, ErrNodeStopped) {
		t.Errorf("Release = %v, want ErrNodeStopped", err)
	}
	if _, err := n.Executor(Target{Node: "exec", WorkType: "ansible-runner"}); !errors.Is(err, ErrNodeStopped) {
		t.Errorf("Executor = %v, want ErrNodeStopped", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("calls on a stopped node took %v", d)
	}
}

// Submit 進行中時 Close：Submit 以 ErrClosed 結束，不等 SubmitTimeout。
func TestSubmitDuringClose(t *testing.T) {
	cfg := testConfig(t)
	n, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	e, err := n.Executor(Target{Node: "exec", WorkType: "ansible-runner"})
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := e.Submit(t.Context(), executor.NewID(1), runner.Job{
			Kwargs:         map[string]any{"ident": "1", "playbook": "site.yml"},
			PrivateDataDir: fstest.MapFS{"project/site.yml": {Data: []byte("- hosts: all\n")}},
		})
		errc <- err
	}()
	time.Sleep(500 * time.Millisecond) // 讓 Submit 開始等待執行節點
	if err := n.Close(t.Context()); err != nil {
		t.Errorf("close: %v", err)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrClosed) {
			t.Errorf("Submit = %v, want ErrClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Submit did not return after Close")
	}
	// 還沒送出的 unit 在 Close 中也要清除（stdin 不可留在磁碟上）。
	entries, err := os.ReadDir(filepath.Join(cfg.DataDir, cfg.NodeID))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("units left in data dir: %v", entries)
	}
}

// 連不上執行節點時回傳錯誤（由呼叫端再試），不在本機留下 unit。
func TestReleaseAbandonedUnreachable(t *testing.T) {
	cfg := testConfig(t)
	n := startNode(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := n.ReleaseAbandoned(ctx, "exec", "job1abc"); err == nil {
		t.Error("release succeeded without an execution node")
	}
	for _, id := range []string{"", "../x", "a b", "a.b"} {
		if err := n.ReleaseAbandoned(t.Context(), "exec", id); err == nil || !strings.Contains(err.Error(), "invalid unit id") {
			t.Errorf("release %q = %v", id, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(cfg.DataDir, cfg.NodeID))
	if err != nil || len(entries) != 0 {
		t.Errorf("data dir = %v, %v", entries, err)
	}
}

// 只有執行節點明確回報已釋放，或沒有這個 unit 時才算成功。
func TestRequestRelease(t *testing.T) {
	n := startNode(t, testConfig(t))
	for reply, want := range map[string]string{
		`{"released": "job1abc"}`:           "",
		"ERROR: unknown work unit job1abc":  "",
		"ERROR: could not verify signature": "could not verify signature",
		`{"release pending": "job1abc"}`:    "unexpected reply",
		"":                                  "unexpected reply",
	} {
		t.Run(reply, func(t *testing.T) {
			client, server := net.Pipe()
			defer func() { _ = client.Close() }()
			go func() {
				defer func() { _ = server.Close() }()
				_, _ = io.WriteString(server, "Receptor Control, node exec\n")
				_, _ = bufio.NewReader(server).ReadString('\n')
				_, _ = io.WriteString(server, reply+"\n")
			}()
			err := n.requestRelease(client, "exec", "job1abc")
			if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
				t.Errorf("err = %v, want %q", err, want)
			}
		})
	}
}
