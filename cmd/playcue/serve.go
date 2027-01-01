package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/elleryq/playcue/internal/api"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
)

// 行程角色（見 ADR 0008）。
const (
	RoleAPI    = "api"
	RoleWorker = "worker"
	RoleAll    = "all"
)

// shutdownTimeout 是收到停止訊號後，等待進行中的 request 完成的時間。
const shutdownTimeout = 10 * time.Second

// readTimeout 是讀取整個 request（含內容）的上限。驗證在讀取內容之前，送出請求的人可以停在內容中間，
// 拖長驗證與處理之間的時間；寫入身分資料前會重新確認憑證（auth.Recheck），其他寫入以這個上限為準
// （ADR 0032）。
const readTimeout = time.Minute

// ServeCmd 啟動 Playcue 伺服器。
type ServeCmd struct {
	Role     string `help:"Process role (${enum})." env:"PLAYCUE_ROLE" enum:"api,worker,all" default:"all"`
	Listen   string `help:"HTTP listen address for the api role." env:"PLAYCUE_LISTEN" default:":8080" placeholder:"ADDR"`
	NodeName string `help:"Node name reported by the API (default: hostname)." env:"PLAYCUE_NODE_NAME" placeholder:"NAME"`
	// 預設與 AWX 相同帶 Secure；以 HTTP 測試時關閉（ADR 0024）。
	SessionCookieSecure bool `help:"Set the Secure attribute on the session cookie." env:"PLAYCUE_SESSION_COOKIE_SECURE" default:"true" negatable:""`

	// 每個取得原始碼的子行程都會使用記憶體與網路，所以限制同時執行的數量（ADR 0052）。
	MaxGitOperations int `help:"Maximum number of concurrent git operations per worker." env:"PLAYCUE_MAX_GIT_OPERATIONS" default:"2" placeholder:"N"`

	Mesh MeshConfig `embed:""`
}

// Run 執行 serve 子指令。
func (c *ServeCmd) Run(g *Globals, logger *slog.Logger) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// 無法繼續執行時（例如 mesh 節點停止）以原因結束行程。
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	defer func() {
		if cause, ok := errors.AsType[*fatalError](context.Cause(ctx)); ok {
			err = errors.Join(err, cause)
		}
	}()

	node, err := c.nodeName()
	if err != nil {
		return err
	}
	logger = logger.With("role", c.Role, "node", node)
	logger.Info("starting playcue", "version", resolveVersion())

	keys, err := g.keyring()
	if err != nil {
		return err
	}
	pool, err := store.Open(ctx, g.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	// serve 不自動執行 migration（見 ADR 0020）。
	if err := store.CheckMigrations(ctx, pool); err != nil {
		return err
	}

	if err := secret.RegisterKeys(ctx, pool, keys); err != nil {
		return err
	}

	st := settings.NewStore(settings.NewDefaultRegistry(), pool, keys, logger)
	sessions := auth.NewSessions(pool, c.SessionCookieSecure)
	tokens := auth.NewTokens(pool, st)
	limiter := auth.NewLimiter(pool, logger)
	if c.Role == RoleWorker || c.Role == RoleAll {
		stopWorker, err := c.startWorker(ctx, fail, services{
			pool: pool, settings: st, keys: keys, sessions: sessions, tokens: tokens, limiter: limiter, logger: logger, node: node,
		})
		if err != nil {
			return err
		}
		// 結束前先停止並等待，才關閉連線池。
		defer stopWorker()
	}
	if c.Role == RoleWorker {
		<-ctx.Done()
		logger.Info("shutting down")
		return nil
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", c.Listen, err)
	}
	creds := credential.New(pool, keys)
	handler := api.NewHandler(api.Options{
		Version:       resolveVersion(),
		Node:          node,
		Settings:      st,
		Users:         identity.New(pool, password.Default(), logger),
		RBAC:          rbac.New(pool, st),
		Sessions:      sessions,
		Tokens:        tokens,
		Credentials:   creds,
		Inventories:   inventory.New(pool),
		Environments:  executionenv.New(pool, creds, st),
		Projects:      project.New(pool),
		JobTemplates:  jobtemplate.New(pool, keys, st),
		AdHocCommands: adhoc.New(pool, keys, st),
		Limiter:       limiter,
		DB:            pool,
		Logger:        logger,
	})
	return serveHTTP(ctx, ln, handler, logger)
}

func (c *ServeCmd) nodeName() (string, error) {
	if c.NodeName != "" {
		return c.NodeName, nil
	}
	name, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("get hostname (set --node-name instead): %w", err)
	}
	return name, nil
}

// serveHTTP 在 ln 上提供 handler。ctx 取消後停止接受新連線，並在
// shutdownTimeout 內等待進行中的 request 完成，逾時則強制關閉連線。
func serveHTTP(ctx context.Context, ln net.Listener, handler http.Handler, logger *slog.Logger) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		// request 的 context 不可隨停止訊號取消，否則進行中的 request 會立刻失敗。
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	logger.Info("listening", "addr", ln.Addr().String())

	select {
	case err := <-errc:
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
	}
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return errors.Join(fmt.Errorf("shut down HTTP server: %w", err), srv.Close())
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve HTTP: %w", err)
	}
	return nil
}
