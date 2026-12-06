// Command receptor-poc 驗證把 receptor 的 Go 套件內嵌到控制平面（issue #12、
// ADR 0005）：控制平面本身是 mesh 上的節點，經由 hop 把 ansible-runner 的工作
// 送到執行節點，並以 internal/runner 解析結果。
//
// 這是 PoC，不是正式的執行器實作；結論見 ADR 0021。
//
// 子指令：
//
//	submit  送出一個 playbook，串流結果直到結束；-exit-after N 在收到 N 個
//	        event 後直接結束行程，模擬控制平面在執行中當掉
//	resume  以同一個 -data-dir 重新建立節點，從頭讀取 -unit 的結果
//
// 寫給之後正式實作的注意事項，見各函式的註解與 ADR 0021「使用時的限制」。
package main

import (
	"archive/zip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing/fstest"
	"time"

	"github.com/ansible/receptor/pkg/backends"
	"github.com/ansible/receptor/pkg/logger"
	"github.com/ansible/receptor/pkg/netceptor"
	"github.com/ansible/receptor/pkg/workceptor"

	"github.com/elleryq/playcue/internal/runner"
)

type options struct {
	nodeID      string
	peer        string
	peerName    string
	certDir     string
	dataDir     string
	target      string
	workType    string
	signKey     string
	noWorkTLS   bool
	pause       int
	exitAfter   int
	cancelAfter int
	unitID      string
	release     bool
	receptorLog string
	timeout     time.Duration
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: receptor-poc submit|resume [flags]")
		os.Exit(2)
	}
	cmd := os.Args[1]
	var o options
	flags := flag.NewFlagSet(cmd, flag.ExitOnError)
	flags.StringVar(&o.nodeID, "node", "playcue", "node ID of the embedded receptor node")
	flags.StringVar(&o.peer, "peer", "127.0.0.1:27323", "address of the peer (hop) to dial")
	flags.StringVar(&o.peerName, "peer-name", "hop", "expected DNS name in the peer's certificate")
	flags.StringVar(&o.certDir, "certs", "certs", "directory with ca.crt, <node>.crt/.key and work_private.pem")
	flags.StringVar(&o.dataDir, "data-dir", "data", "workceptor data directory")
	flags.StringVar(&o.target, "target", "exec", "execution node")
	flags.StringVar(&o.workType, "work-type", "ansible-runner", "work type on the execution node")
	flags.StringVar(&o.signKey, "sign-key", "work_private.pem", "RSA private key (in -certs) used to sign work; empty disables signing")
	flags.BoolVar(&o.noWorkTLS, "no-work-tls", false, "submit work without TLS to the remote control service (only to test that it is rejected)")
	flags.IntVar(&o.pause, "pause", 0, "seconds the playbook pauses between two tasks")
	flags.IntVar(&o.exitAfter, "exit-after", 0, "exit the process after N events without releasing the unit")
	flags.IntVar(&o.cancelAfter, "cancel-after", 0, "cancel the unit after N events")
	flags.StringVar(&o.unitID, "unit", "", "unit ID to resume")
	flags.BoolVar(&o.release, "release", true, "release the unit after it finishes")
	flags.StringVar(&o.receptorLog, "receptor-log", "warning", "receptor log level")
	flags.DurationVar(&o.timeout, "timeout", 3*time.Minute, "timeout of the job (not of the mesh node)")
	_ = flags.Parse(os.Args[2:])

	if err := run(cmd, o); err != nil {
		slog.Error("poc failed", "err", err)
		os.Exit(1)
	}
}

func run(cmd string, o options) error {
	// mesh 節點的生命週期跟著行程，不跟著單一 job：節點用 nodeCtx，
	// job 的逾時只套用在 jobCtx。
	nodeCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	jobCtx, cancel := context.WithTimeout(nodeCtx, o.timeout)
	defer cancel()

	n, err := startNode(nodeCtx, o, slog.Default().With("component", "receptor"))
	if err != nil {
		return err
	}
	defer n.shutdown()
	// 節點可能自行關閉（例如 mesh 上有重複的 node ID），行程卻還活著；
	// 正式實作要讓 readiness 失敗或結束行程，PoC 只取消 job。
	go func() {
		<-n.nc.NetceptorDone()
		if !n.closing.Load() {
			slog.Error("mesh node stopped unexpectedly")
			cancel()
		}
	}()

	switch cmd {
	case "submit":
		return submit(jobCtx, n, o)
	case "resume":
		return resume(jobCtx, n, o)
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// node 是內嵌的 receptor 節點。
type node struct {
	nc      *netceptor.Netceptor
	w       *workceptor.Workceptor
	dataDir string
	closing atomic.Bool
}

// startNode 建立 mesh 節點。順序有意義：
//
//  1. receptor 的全域 log 設定。
//  2. netceptor 與 TLS 設定。
//  3. workceptor.New：會掃描 data dir，並在背景接續還沒結束的 unit。
//  4. 設定 SigningKey 與 MainInstance。接續的 unit 在背景可能需要簽章
//     （例如還沒完成的 release），要在有連線之前設定好。
//  5. 最後才 AddBackend 連上 mesh，背景的 unit 有路由之後才會開始動作。
//
// workceptor.New 讀取 status 檔失敗時的錯誤路徑會用到 MainInstance，
// 這時它還是 nil；這是上游的限制（receptor 本身的初始化也一樣）。
func startNode(ctx context.Context, o options, log *slog.Logger) (*node, error) {
	level, err := logger.GetLogLevelByName(o.receptorLog)
	if err != nil {
		return nil, err
	}
	logger.SetGlobalLogLevel(level)
	// RegisterLogger 是全域的 hook：所有 ReceptorLogger 的輸出都交給它。
	// 訊息由 receptor 格式化，沒有結構化屬性（ADR 0021 記錄為 ADR 0018 的例外）。
	logger.RegisterLogger(func(level int, format string, v ...any) {
		if level > logger.GetLogLevel() {
			return
		}
		lv := slog.LevelDebug
		switch level {
		case logger.ErrorLevel:
			lv = slog.LevelError
		case logger.WarningLevel:
			lv = slog.LevelWarn
		case logger.InfoLevel:
			lv = slog.LevelInfo
		}
		log.Log(context.Background(), lv, strings.TrimSpace(fmt.Sprintf(format, v...)))
	})

	nc := netceptor.New(ctx, o.nodeID)
	n := &node{nc: nc}
	ok := false
	defer func() {
		if !ok {
			n.shutdown()
		}
	}()

	cert, err := tls.LoadX509KeyPair(filepath.Join(o.certDir, o.nodeID+".crt"), filepath.Join(o.certDir, o.nodeID+".key"))
	if err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(filepath.Join(o.certDir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("no CA certificate found")
	}
	// mesh 連線與送出工作都用同一份 client 設定；GetClientTLSConfig 依用途加上
	// 主機名稱（DNS）或 receptor node ID 的檢查。
	if err := nc.SetClientTLSConfig("mtls", &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      roots,
		MinVersion:   tls.VersionTLS12,
	}, nil); err != nil {
		return nil, err
	}

	// data dir 內的 stdin 含有注入的憑證，只給本行程的使用者讀。
	if err := os.MkdirAll(o.dataDir, 0o700); err != nil {
		return nil, err
	}
	w, err := workceptor.New(ctx, nc, o.dataDir)
	if err != nil {
		return nil, err
	}
	// workceptor 的部分錯誤路徑直接使用全域的 MainInstance，沒設定會 nil panic。
	workceptor.MainInstance = w
	if o.signKey != "" {
		w.SigningKey = filepath.Join(o.certDir, o.signKey)
	}
	n.w = w
	// workceptor.New 把 data dir 設為 <dataDir>/<nodeID>，換了 node ID 就找不到舊的 unit。
	n.dataDir = filepath.Join(o.dataDir, o.nodeID)

	meshTLS, err := nc.GetClientTLSConfig("mtls", o.peerName, netceptor.ExpectedHostnameTypeDNS)
	if err != nil {
		return nil, err
	}
	dialer, err := backends.NewTCPDialer(o.peer, true, meshTLS, nc.GetLogger())
	if err != nil {
		return nil, err
	}
	if err := nc.AddBackend(dialer); err != nil {
		return nil, err
	}
	ok = true
	return n, nil
}

func (n *node) shutdown() {
	if n.closing.Swap(true) {
		return
	}
	n.nc.Shutdown()
	<-n.nc.NetceptorDone()
}

// poll 每隔 interval 呼叫 fn，直到 fn 回傳 true、錯誤，或 ctx 結束。
func poll(ctx context.Context, interval time.Duration, fn func() (bool, error)) error {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		done, err := fn()
		if err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (n *node) waitRoute(ctx context.Context, target string) error {
	start := time.Now()
	err := poll(ctx, 200*time.Millisecond, func() (bool, error) {
		_, err := n.nc.PathCost(target)
		return err == nil, nil
	})
	if err != nil {
		return fmt.Errorf("no route to %s: %w", target, err)
	}
	slog.Info("route to target", "target", target, "after", time.Since(start).Round(time.Millisecond))
	return nil
}

func submit(ctx context.Context, n *node, o options) error {
	if err := n.waitRoute(ctx, o.target); err != nil {
		return err
	}

	// 正式實作一定要用 tlsClient 並簽章：stdin 含有注入的憑證，沒有 work TLS
	// 時 hop 讀得到明文（上游只在 params 有 secret_* 時拒絕非 TLS）。
	tlsClient := "mtls"
	if o.noWorkTLS {
		tlsClient = ""
	}
	// ttl 空字串表示不過期：執行節點一直連不上時，unit 會一直 pending。
	unit, err := n.w.AllocateRemoteUnit(o.target, o.workType, "", tlsClient, "", o.signKey != "", nil)
	if err != nil {
		return fmt.Errorf("allocate: %w", err)
	}
	slog.Info("unit allocated", "unit", unit.ID(), "dir", unit.UnitDir())

	// 與 controlsvc 的 work submit 相同：stdin 寫到 unit 目錄的 stdin 檔，
	// 再 StartUnit。remote unit 啟動後把這個檔案送到執行節點。
	if err := writeStdin(unit.UnitDir(), playbookJob(o.pause)); err != nil {
		return err
	}
	if err := accepted(n.w.StartUnit(unit.ID())); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	err = follow(ctx, n, unit.ID(), o)
	if err != nil {
		if st, serr := n.w.UnitStatus(unit.ID()); serr == nil {
			slog.Info("unit status", "state", workceptor.WorkStateToString(st.State), "detail", st.Detail)
		}
	}
	return err
}

// accepted 把 ErrPending 視為已受理：Start、Cancel、Release 第一次連不上
// 執行節點時回傳 ErrPending，並在背景持續重試；unit 的狀態才是準確的。
func accepted(err error) error {
	if errors.Is(err, workceptor.ErrPending) {
		slog.Warn("remote node unreachable, retrying in background")
		return nil
	}
	return err
}

func resume(ctx context.Context, n *node, o options) error {
	if o.unitID == "" {
		return errors.New("-unit is required")
	}
	// 不需要另外呼叫什麼：workceptor.New 已經掃描 data dir，並在背景接續
	// 還沒結束的 remote unit。ListKnownUnitIDs 只是列出來。
	slog.Info("known units", "ids", n.w.ListKnownUnitIDs())
	return follow(ctx, n, o.unitID, o)
}

// follow 從頭讀取 unit 的結果交給 runner.Process，並等 unit 進入結束狀態。
func follow(ctx context.Context, n *node, unitID string, o options) error {
	// GetResults 只在 unit Succeeded／Failed 且讀完 stdout 時才關閉 channel；
	// Canceled 不算結束。每次讀取用自己的 ctx，結束時取消，否則上游的讀檔
	// goroutine 與 fd 會一直留著。
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results, err := n.w.GetResults(rctx, unitID, 0)
	if err != nil {
		return fmt.Errorf("results: %w", err)
	}
	pr, pw := io.Pipe()
	go func() {
		for b := range results {
			if _, err := pw.Write(b); err != nil {
				return
			}
		}
		if err := rctx.Err(); err != nil {
			pw.CloseWithError(err)
			return
		}
		pw.CloseWithError(errors.New("result stream closed before eof"))
	}()

	events := 0
	res, err := runner.Process(pr, runner.Handler{
		Status: func(s runner.Status) error {
			slog.Info("runner status", "status", s.Status, "explanation", s.JobExplanation)
			return nil
		},
		Event: func(e runner.Event) error {
			events++
			slog.Info("event", "counter", e.Counter, "event", e.Event)
			if o.exitAfter > 0 && events >= o.exitAfter {
				// 刻意不關閉 mesh 連線、不 release，模擬當機。hop 上的舊連線
				// 要等逾時，同一個 node ID 重新連上時路由會延遲。
				slog.Warn("exiting without release to simulate a crash", "unit", unitID)
				os.Exit(3)
			}
			if o.cancelAfter > 0 && events == o.cancelAfter {
				slog.Warn("canceling unit", "unit", unitID)
				if err := accepted(n.w.CancelUnit(unitID)); err != nil {
					return fmt.Errorf("cancel: %w", err)
				}
			}
			return nil
		},
		Artifacts: func(z *zip.Reader) error {
			slog.Info("artifacts", "files", len(z.File))
			return nil
		},
	})
	cancel()
	_ = pr.Close()
	switch {
	case err != nil && o.cancelAfter > 0:
		// 取消後結果串流不保證有 eof（執行節點在 SIGINT 逾時後送 SIGKILL）；
		// 以 unit 的狀態為準。
		slog.Warn("result stream ended early after cancel", "err", err)
	case err != nil:
		return fmt.Errorf("process: %w", err)
	}
	rc := -1
	if res.RC != nil {
		rc = *res.RC
	}
	slog.Info("runner result", "status", res.Status.Status, "rc", rc, "events", events)

	// unit 的狀態（receptor 端）與 runner 的結果是兩回事；等 unit 結束。
	err = poll(ctx, 200*time.Millisecond, func() (bool, error) {
		st, err := n.w.UnitStatus(unitID)
		if err != nil {
			return false, err
		}
		// IsComplete 不含 Canceled。
		if workceptor.IsComplete(st.State) || st.State == workceptor.WorkStateCanceled {
			slog.Info("unit status", "state", workceptor.WorkStateToString(st.State), "detail", st.Detail)
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	if o.release {
		return n.release(ctx, unitID)
	}
	return nil
}

// release 釋放 unit，並等本機的 unit 目錄（含 stdin）刪除。remote unit 的
// release 是非同步的：執行節點上的 unit 釋放後，才在背景刪除本機目錄。
// 不等的話，行程結束時 stdin 會留在 data dir，要到下次以同一個 data dir
// 啟動才會清除。
func (n *node) release(ctx context.Context, unitID string) error {
	if err := accepted(n.w.ReleaseUnit(unitID, false)); err != nil {
		return fmt.Errorf("release: %w", err)
	}
	dir := filepath.Join(n.dataDir, unitID)
	err := poll(ctx, 100*time.Millisecond, func() (bool, error) {
		_, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		return fmt.Errorf("release did not finish, %s is still on disk: %w", dir, err)
	}
	slog.Info("unit released", "unit", unitID)
	return nil
}

func writeStdin(dir string, job runner.Job) error {
	f, err := os.OpenFile(filepath.Join(dir, "stdin"), //nolint:gosec // dir 是 workceptor 配置的 unit 目錄
		os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := runner.Transmit(f, job); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func playbookJob(pause int) runner.Job {
	playbook := `- hosts: localhost
  gather_facts: false
  tasks:
    - ansible.builtin.debug:
        msg: before pause
    - ansible.builtin.pause:
        seconds: ` + fmt.Sprint(pause) + `
      when: ` + fmt.Sprint(pause > 0) + `
    - ansible.builtin.debug:
        msg: after pause
`
	return runner.Job{
		Kwargs: map[string]any{"ident": "1", "playbook": "site.yml"},
		PrivateDataDir: fstest.MapFS{
			"project/site.yml": {Data: []byte(playbook), Mode: 0o644},
			// Containerfile.exec 以 python3.12 的 pip 安裝 ansible-core。
			"inventory/hosts": {Data: []byte("localhost ansible_connection=local ansible_python_interpreter=python3.12\n"), Mode: 0o644},
		},
	}
}
