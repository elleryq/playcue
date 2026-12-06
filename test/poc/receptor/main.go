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
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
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
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	fs.StringVar(&o.nodeID, "node", "playcue", "node ID of the embedded receptor node")
	fs.StringVar(&o.peer, "peer", "127.0.0.1:27323", "address of the peer (hop) to dial")
	fs.StringVar(&o.peerName, "peer-name", "hop", "expected DNS name in the peer's certificate")
	fs.StringVar(&o.certDir, "certs", "certs", "directory with ca.crt, <node>.crt/.key and work_private.pem")
	fs.StringVar(&o.dataDir, "data-dir", "data", "workceptor data directory")
	fs.StringVar(&o.target, "target", "exec", "execution node")
	fs.StringVar(&o.workType, "work-type", "ansible-runner", "work type on the execution node")
	fs.StringVar(&o.signKey, "sign-key", "work_private.pem", "RSA private key (in -certs) used to sign work; empty disables signing")
	fs.BoolVar(&o.noWorkTLS, "no-work-tls", false, "submit work without TLS to the remote control service")
	fs.IntVar(&o.pause, "pause", 0, "seconds the playbook pauses between two tasks")
	fs.IntVar(&o.exitAfter, "exit-after", 0, "exit the process after N events without releasing the unit")
	fs.IntVar(&o.cancelAfter, "cancel-after", 0, "cancel the unit after N events")
	fs.StringVar(&o.unitID, "unit", "", "unit ID to resume")
	fs.BoolVar(&o.release, "release", true, "release the unit after it finishes")
	fs.StringVar(&o.receptorLog, "receptor-log", "warning", "receptor log level")
	fs.DurationVar(&o.timeout, "timeout", 3*time.Minute, "overall timeout")
	_ = fs.Parse(os.Args[2:])

	if err := run(cmd, o); err != nil {
		slog.Error("poc failed", "err", err)
		os.Exit(1)
	}
}

func run(cmd string, o options) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	switch cmd {
	case "submit":
		return submit(ctx, o)
	case "resume":
		return resume(ctx, o)
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// node 是內嵌的 receptor 節點。
type node struct {
	nc *netceptor.Netceptor
	w  *workceptor.Workceptor
}

func startNode(ctx context.Context, o options) (*node, error) {
	// receptor 的 log 等級是全域的；輸出改接到 slog。
	level, err := logger.GetLogLevelByName(o.receptorLog)
	if err != nil {
		return nil, err
	}
	logger.SetGlobalLogLevel(level)

	// RegisterLogger 也是全域的：所有 ReceptorLogger 的輸出都交給這個函式。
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
		slog.Log(context.Background(), lv, strings.TrimSpace(fmt.Sprintf(format, v...)), "component", "receptor")
	})

	nc := netceptor.New(ctx, o.nodeID)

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

	w, err := workceptor.New(ctx, nc, o.dataDir)
	if err != nil {
		return nil, err
	}
	// workceptor 的部分錯誤路徑直接使用全域的 MainInstance（例如關閉 status
	// 檔的 lock 失敗時），沒設定會 nil pointer panic。
	workceptor.MainInstance = w
	if o.signKey != "" {
		w.SigningKey = filepath.Join(o.certDir, o.signKey)
	}
	return &node{nc: nc, w: w}, nil
}

func (n *node) waitRoute(ctx context.Context, target string) error {
	start := time.Now()
	for {
		if _, err := n.nc.PathCost(target); err == nil {
			slog.Info("route to target", "target", target, "after", time.Since(start).Round(time.Millisecond))
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no route to %s: %w", target, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (n *node) shutdown() {
	n.nc.Shutdown()
	<-n.nc.NetceptorDone()
}

func submit(ctx context.Context, o options) error {
	n, err := startNode(ctx, o)
	if err != nil {
		return err
	}
	defer n.shutdown()
	if err := n.waitRoute(ctx, o.target); err != nil {
		return err
	}

	tlsClient := "mtls"
	if o.noWorkTLS {
		tlsClient = ""
	}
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
	// 第一次連不上執行節點時回傳 ErrPending，並在背景持續重試；不是失敗。
	switch err := n.w.StartUnit(unit.ID()); {
	case errors.Is(err, workceptor.ErrPending):
		slog.Warn("start pending, retrying in background", "unit", unit.ID())
	case err != nil:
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

func resume(ctx context.Context, o options) error {
	if o.unitID == "" {
		return errors.New("-unit is required")
	}
	n, err := startNode(ctx, o)
	if err != nil {
		return err
	}
	defer n.shutdown()
	// ListKnownUnitIDs 掃描 data dir，重新開始監看還沒結束的 remote unit
	// （receptor 本身啟動時也是這樣做）。
	slog.Info("known units", "ids", n.w.ListKnownUnitIDs())
	return follow(ctx, n, o.unitID, o)
}

// follow 從頭讀取 unit 的結果交給 runner.Process，並等 unit 進入結束狀態。
func follow(ctx context.Context, n *node, unitID string, o options) error {
	results, err := n.w.GetResults(ctx, unitID, 0)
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
				slog.Warn("exiting without release to simulate a crash", "unit", unitID)
				os.Exit(3)
			}
			if o.cancelAfter > 0 && events == o.cancelAfter {
				slog.Warn("canceling unit", "unit", unitID)
				if err := n.w.CancelUnit(unitID); err != nil {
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
	_ = pr.Close()
	switch {
	case err != nil && o.cancelAfter > 0:
		// 取消後結果串流可能沒有 eof；以 unit 的狀態為準。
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
	for {
		st, err := n.w.UnitStatus(unitID)
		if err != nil {
			return err
		}
		// IsComplete 不含 Canceled。
		if workceptor.IsComplete(st.State) || st.State == workceptor.WorkStateCanceled {
			slog.Info("unit status", "state", workceptor.WorkStateToString(st.State), "detail", st.Detail)
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if o.release {
		if err := n.w.ReleaseUnit(unitID, false); err != nil {
			return fmt.Errorf("release: %w", err)
		}
		slog.Info("unit released", "unit", unitID)
	}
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
			"inventory/hosts":  {Data: []byte("localhost ansible_connection=local ansible_python_interpreter=python3.12\n"), Mode: 0o644},
		},
	}
}
