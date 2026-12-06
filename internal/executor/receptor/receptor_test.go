package receptor

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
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
	_, err = e.Submit(ctx, runner.Job{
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
	if _, err := e.Submit(t.Context(), runner.Job{}); err == nil {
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
