package receptor

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ansible/receptor/pkg/backends"
	"github.com/ansible/receptor/pkg/certificates"
	"github.com/ansible/receptor/pkg/logger"
	"github.com/ansible/receptor/pkg/netceptor"
	"github.com/ansible/receptor/pkg/workceptor"
)

// tlsClientName 是向 netceptor 註冊的 client TLS 設定名稱。mesh 連線與送出
// 工作共用同一份設定，GetClientTLSConfig 依用途加上主機名稱或 node ID 的檢查。
const tlsClientName = "playcue"

// DefaultSigningExpiration 是工作簽章（JWT）的預設有效期，與 receptor 相同。
const DefaultSigningExpiration = 5 * time.Minute

const (
	// pingInterval 是 Watch 檢查執行節點的間隔。
	pingInterval = 2 * time.Second
	pingTimeout  = 5 * time.Second
	// pingMaxAge 是多久沒有回應就視為連不到，容許遺失幾次。
	pingMaxAge = 20 * time.Second
)

// Config 是 mesh 節點的設定。檔案路徑都由呼叫端提供，Start 不會修改它們。
type Config struct {
	// NodeID 是本節點在 mesh 上的 node ID，必須唯一（見 ADR 0021），
	// Cert 必須是含這個 node ID 的憑證。
	NodeID string
	// Peers 是主動連線的 peer 位址（host:port），例如 hop 或執行節點。
	// 以 mTLS 連線，peer 的憑證必須含有位址中的主機名稱。
	Peers []string
	// CACert 是驗證 peer 與執行節點憑證的 CA（PEM）。
	CACert string
	// Cert、Key 是本節點的憑證與私鑰（PEM），mesh 連線與送出工作都使用。
	Cert, Key string
	// SigningKey 是工作簽章用的 RSA 私鑰（PEM）。送出工作一定要簽章，
	// 不提供關閉的設定。
	SigningKey string
	// SigningExpiration 是簽章的有效期；零值表示 DefaultSigningExpiration。
	SigningExpiration time.Duration
	// DataDir 是 workceptor 的 data dir。unit 存放在 <DataDir>/<NodeID>/，
	// 其中的 stdin 含有注入的憑證，該目錄以 0700 建立。使用每個行程各自
	// 的暫存目錄，結束後刪除：workceptor 會自動接續目錄中之前的 unit，與資料庫的
	// 狀態無關（ADR 0048）。
	DataDir string
	// Logger 接收 receptor 的 log；nil 表示不輸出。
	Logger *slog.Logger
}

func (c *Config) validate() error {
	var missing []string
	for _, f := range []struct{ name, v string }{
		{"node ID", c.NodeID}, {"CA certificate", c.CACert}, {"certificate", c.Cert},
		{"key", c.Key}, {"signing key", c.SigningKey}, {"data dir", c.DataDir},
	} {
		if f.v == "" {
			missing = append(missing, f.name)
		}
	}
	if len(c.Peers) == 0 {
		missing = append(missing, "peers")
	}
	if len(missing) > 0 {
		return fmt.Errorf("receptor: missing %s", strings.Join(missing, ", "))
	}
	if c.SigningExpiration < 0 {
		return errors.New("receptor: signing expiration must not be negative")
	}
	return nil
}

// ErrNodeStopped 表示 mesh 節點不是因為 Close 而停止：Start 的 ctx 結束，
// 或節點自行停止（例如 mesh 上有重複的 node ID）。
var ErrNodeStopped = errors.New("receptor: mesh node stopped")

// ErrClosed 表示 mesh 節點已經（或正在）Close。
var ErrClosed = errors.New("receptor: mesh node is closed")

// active 確保同一個行程只有一個 mesh 節點：receptor 的 log hook 與
// workceptor.MainInstance 都是全域的（見 ADR 0021）。
var active atomic.Bool

// Node 是內嵌的 receptor mesh 節點。以 Executor 取得送到某個執行節點的執行器。
type Node struct {
	nc       *netceptor.Netceptor
	w        *workceptor.Workceptor
	unitsDir string // <DataDir>/<NodeID>
	// ctx 是節點的生命週期，mesh 節點停止或 Close 時結束。存在 struct 中是
	// 刻意的：receptor 的背景工作與各 job 的等待都要跟著節點結束。
	ctx    context.Context
	cancel context.CancelFunc

	done chan struct{} // mesh 節點停止後關閉
	err  error         // done 關閉後才可讀

	// mu 保護 closing，並讓 releases.Add 一定發生在 Close 的 Wait 之前。
	mu       sync.Mutex
	closing  bool
	releases sync.WaitGroup
}

// Start 建立 mesh 節點並開始連線到 peers。ctx 是節點的生命週期（例如 worker
// 行程），不可使用單一 job 或請求的 ctx；ctx 結束時節點停止。
//
// 同一個行程同時只能有一個節點。Close 不等 receptor 的背景 goroutine
// 全部結束，因此 Close 之後再 Start 只用於測試；正式環境一個行程只 Start
// 一次。
func Start(ctx context.Context, cfg Config) (_ *Node, err error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if !active.CompareAndSwap(false, true) {
		return nil, errors.New("receptor: a mesh node is already running in this process")
	}
	defer func() {
		if err != nil {
			active.Store(false)
		}
	}()

	clientTLS, err := loadClientTLS(cfg)
	if err != nil {
		return nil, err
	}
	// 先確認簽章金鑰可以讀取；workceptor 每次簽章時才讀檔，錯誤要到送出才會發現。
	if _, err := certificates.LoadPrivateKey(cfg.SigningKey, &certificates.OsWrapper{}); err != nil {
		return nil, fmt.Errorf("receptor: load signing key: %w", err)
	}
	unitsDir := filepath.Join(cfg.DataDir, cfg.NodeID)
	if err := ensurePrivateDir(unitsDir); err != nil {
		return nil, err
	}

	setLogger(cfg.Logger)

	ctx, cancel := context.WithCancel(ctx)
	n := &Node{
		unitsDir: unitsDir,
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	n.nc = netceptor.New(ctx, cfg.NodeID)
	defer func() {
		if err != nil {
			cancel()
			<-n.nc.NetceptorDone()
		}
	}()
	if err := n.nc.SetClientTLSConfig(tlsClientName, clientTLS, nil); err != nil {
		return nil, fmt.Errorf("receptor: client TLS: %w", err)
	}

	// 初始化順序有意義（ADR 0021）：workceptor.New 會掃描 data dir，並在背景
	// 接續還沒結束的 unit，其中未完成的 cancel／release 需要簽章；因此先設定
	// SigningKey 與 MainInstance，最後才 AddBackend 連上 mesh。
	n.w, err = workceptor.New(ctx, n.nc, cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("receptor: workceptor: %w", err)
	}
	n.w.SigningKey = cfg.SigningKey
	n.w.SigningExpiration = cmp.Or(cfg.SigningExpiration, DefaultSigningExpiration)
	// workceptor 的部分錯誤路徑直接使用全域的 MainInstance，沒設定會 nil panic。
	workceptor.MainInstance = n.w

	for _, peer := range cfg.Peers {
		host, _, err := net.SplitHostPort(peer)
		if err != nil {
			return nil, fmt.Errorf("receptor: peer %q: %w", peer, err)
		}
		meshTLS, err := n.nc.GetClientTLSConfig(tlsClientName, host, netceptor.ExpectedHostnameTypeDNS)
		if err != nil {
			return nil, fmt.Errorf("receptor: peer %q: %w", peer, err)
		}
		dialer, err := backends.NewTCPDialer(peer, true, meshTLS, n.nc.GetLogger())
		if err != nil {
			return nil, fmt.Errorf("receptor: peer %q: %w", peer, err)
		}
		if err := n.nc.AddBackend(dialer); err != nil {
			return nil, fmt.Errorf("receptor: peer %q: %w", peer, err)
		}
	}

	go n.watch(ctx)
	return n, nil
}

// watch 在 mesh 節點停止時記錄原因並關閉 done。netceptor 偵測到重複的
// node ID 時會自行停止，行程卻還活著，因此呼叫端要監看 Done。
func (n *Node) watch(ctx context.Context) {
	<-n.nc.NetceptorDone()
	switch {
	case n.isClosing():
	case ctx.Err() != nil:
		n.err = context.Cause(ctx)
	default:
		n.err = ErrNodeStopped
		currentLogger().Error("mesh node stopped unexpectedly")
	}
	// 讓等待中的 release 等也結束。
	n.cancel()
	close(n.done)
}

// Done 回傳在 mesh 節點停止後關閉的 channel。
func (n *Node) Done() <-chan struct{} { return n.done }

// Err 在 Done 關閉後回傳節點停止的原因：Close 為 nil，ctx 結束為 ctx 的
// cause，其他情況為 ErrNodeStopped。Done 關閉前回傳 nil。
func (n *Node) Err() error {
	select {
	case <-n.done:
		return n.err
	default:
		return nil
	}
}

// Close 等待進行中的 Release 完成（或 ctx 結束）後停止 mesh 節點。Close
// 開始後，Submit、Release 等都回傳 ErrClosed。還沒 Release 的 unit 留在
// data dir，由呼叫端刪除；執行節點上的以 ReleaseAbandoned 清除。
func (n *Node) Close(ctx context.Context) error {
	n.mu.Lock()
	already := n.closing
	n.closing = true
	n.mu.Unlock()
	if already {
		<-n.done
		return nil
	}
	defer active.Store(false)

	waited := make(chan struct{})
	go func() {
		n.releases.Wait()
		close(waited)
	}()
	var err error
	select {
	case <-waited:
	case <-ctx.Done():
		err = fmt.Errorf("receptor: close: pending releases did not finish: %w", ctx.Err())
	}
	n.cancel()
	<-n.done
	return err
}

func (n *Node) isClosing() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.closing
}

// stopErr 回傳節點無法再使用的原因；節點仍可使用時回傳 nil。
func (n *Node) stopErr() error {
	if n.isClosing() {
		return ErrClosed
	}
	if n.ctx.Err() != nil {
		return ErrNodeStopped
	}
	return nil
}

// beginRelease 登記一個進行中的 release，讓 Close 等它完成。Close 開始後
// 回傳 ErrClosed。
func (n *Node) beginRelease() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closing {
		return ErrClosed
	}
	if n.ctx.Err() != nil {
		return ErrNodeStopped
	}
	n.releases.Add(1)
	return nil
}

// WaitRoute 等到 mesh 上有到 node 的路由，或 ctx 結束。Submit 不需要先
// 呼叫它，主要用於健康檢查與測試。
func (n *Node) WaitRoute(ctx context.Context, node string) error {
	return poll(ctx, 200*time.Millisecond, func() (bool, error) {
		_, err := n.nc.PathCost(node)
		return err == nil, nil
	})
}

// Watch 開始定期 ping nodes，直到 mesh 節點停止。回傳的函式列出目前連得到的，依 nodes 的順序。
//
// 不只看路由：主機直接消失（沒有關閉連線）時，路由會一直留著。
func (n *Node) Watch(nodes []string) (reachable func() []string) {
	replied := make([]atomic.Pointer[time.Time], len(nodes)) // 最近一次收到回應的時間
	for i, node := range nodes {
		// 各節點分開，其中一個卡住時不影響其他的。
		go func() {
			_ = poll(n.ctx, pingInterval, func() (bool, error) {
				if n.ping(node) {
					replied[i].Store(new(time.Now()))
				}
				return false, nil
			})
		}()
	}
	return func() []string {
		out := []string{}
		for i, node := range nodes {
			if t := replied[i].Load(); t != nil && time.Since(*t) < pingMaxAge && n.stopErr() == nil {
				out = append(out, node)
			}
		}
		return out
	}
}

func (n *Node) ping(node string) bool {
	if _, err := n.nc.PathCost(node); err != nil {
		return false // 沒有路由
	}
	// 上游的 goroutine 在 ctx 結束時才全部返回，所以每次使用自己的 ctx。
	ctx, cancel := context.WithTimeout(n.ctx, pingTimeout)
	defer cancel()
	_, _, err := n.nc.Ping(ctx, node, n.nc.MaxForwardingHops())
	return err == nil
}

func loadClientTLS(cfg Config) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(cfg.Cert, cfg.Key)
	if err != nil {
		return nil, fmt.Errorf("receptor: load certificate: %w", err)
	}
	caPEM, err := os.ReadFile(cfg.CACert)
	if err != nil {
		return nil, fmt.Errorf("receptor: read CA certificate: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("receptor: no certificate found in %s", cfg.CACert)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      roots,
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// ensurePrivateDir 建立只有本行程的使用者能讀取的目錄；目錄已存在時把權限
// 改為 0700（unit 的 stdin 含有注入的憑證）。
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("receptor: create data dir: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("receptor: data dir: %w", err)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // 目錄需要執行權限才能進入，0700 已是只有擁有者可用
			return fmt.Errorf("receptor: data dir: %w", err)
		}
	}
	return nil
}

// dirExists 回傳目錄是否還在。
func dirExists(dir string) (bool, error) {
	_, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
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
			return context.Cause(ctx)
		case <-t.C:
		}
	}
}

// receptor 的 log hook（logger.RegisterLogger）是沒有同步的全域變數，只在
// 第一次 Start 時設定一次，之後改由 atomic 指標切換實際的 logger。
// 這是 ADR 0018「logger 由參數傳入」的例外（見 ADR 0021）。
var (
	slogger      atomic.Pointer[slog.Logger]
	registerHook = sync.OnceFunc(func() {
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
			currentLogger().Log(context.Background(), lv, strings.TrimSpace(fmt.Sprintf(format, v...)))
		})
	})
)

func setLogger(l *slog.Logger) {
	if l == nil {
		l = discard
	}
	l = l.With("component", "receptor")
	slogger.Store(l)
	// receptor 的 log 等級也是全域的；依 logger 啟用的最低等級設定，
	// 避免 receptor 先格式化再被 slog 丟掉。
	ctx := context.Background()
	level := logger.ErrorLevel
	switch {
	case l.Enabled(ctx, slog.LevelDebug):
		level = logger.DebugLevel
	case l.Enabled(ctx, slog.LevelInfo):
		level = logger.InfoLevel
	case l.Enabled(ctx, slog.LevelWarn):
		level = logger.WarningLevel
	}
	logger.SetGlobalLogLevel(level)
	registerHook()
}

var discard = slog.New(slog.DiscardHandler)

func currentLogger() *slog.Logger {
	if l := slogger.Load(); l != nil {
		return l
	}
	return discard
}
