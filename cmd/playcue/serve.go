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
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/api"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/bus"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/snapshot"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/worker"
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

// cleanupInterval 是負責者刪除過期的 session、token 與超過保留天數的稽核紀錄的間隔。
const cleanupInterval = 10 * time.Minute

// ServeCmd 啟動 Playcue 伺服器。
type ServeCmd struct {
	Role     string `help:"Process role (${enum})." env:"PLAYCUE_ROLE" enum:"api,worker,all" default:"all"`
	Listen   string `help:"HTTP listen address for the api role." env:"PLAYCUE_LISTEN" default:":8080" placeholder:"ADDR"`
	NodeName string `help:"Node name reported by the API (default: hostname)." env:"PLAYCUE_NODE_NAME" placeholder:"NAME"`
	// 預設與 AWX 相同帶 Secure；以 HTTP 測試時關閉（ADR 0024）。
	SessionCookieSecure bool `help:"Set the Secure attribute on the session cookie." env:"PLAYCUE_SESSION_COOKIE_SECURE" default:"true" negatable:""`
}

// Run 執行 serve 子指令。
func (c *ServeCmd) Run(g *Globals, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
		// 結束前先停止並等待，才關閉連線池。
		workerCtx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		w := &worker.Worker{Conn: pool, Logger: logger, Name: node}
		wg.Go(func() { w.Run(workerCtx) })
		leader := &bus.Leader{Pool: pool, Logger: logger}
		wg.Go(func() {
			leader.Run(workerCtx, func(ctx context.Context) {
				lead(ctx, pool, st, sessions, tokens, limiter, logger)
			})
		})
		defer wg.Wait()
		defer cancel()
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
	handler := api.NewHandler(api.Options{
		Version:     resolveVersion(),
		Node:        node,
		Settings:    st,
		Users:       identity.New(pool, password.Default(), logger),
		RBAC:        rbac.New(pool, st),
		Sessions:    sessions,
		Tokens:      tokens,
		Credentials: credential.New(pool, keys),
		Inventories: inventory.New(pool),
		Limiter:     limiter,
		DB:          pool,
		Logger:      logger,
	})
	return serveHTTP(ctx, ln, handler, logger)
}

// lead 執行同一時間只需要一個副本做的工作，直到 ctx 取消（ADR 0042）。
func lead(ctx context.Context, pool *pgxpool.Pool, st *settings.Store, sessions *auth.Sessions, tokens *auth.Tokens,
	limiter *auth.Limiter, logger *slog.Logger,
) {
	reaper := &worker.Reaper{Conn: pool, Logger: logger}
	cleaner := &audit.Cleaner{Conn: pool, Logger: logger, Retention: func(ctx context.Context) (int64, error) {
		return st.Int(ctx, settings.ActivityRetentionDays)
	}}
	snapshots := &snapshot.Cleaner{Store: snapshot.NewPostgres(pool), Logger: logger, Keep: func(ctx context.Context) (int64, error) {
		return st.Int(ctx, settings.ProjectSnapshotRetention)
	}}
	var wg sync.WaitGroup
	wg.Go(func() { reaper.Run(ctx) })
	wg.Go(func() { snapshots.Run(ctx, cleanupInterval) })
	wg.Go(func() { sessions.RunCleanup(ctx, cleanupInterval, logger) })
	wg.Go(func() { tokens.RunCleanup(ctx, cleanupInterval, logger) })
	wg.Go(func() { limiter.RunCleanup(ctx, cleanupInterval, logger) })
	wg.Go(func() { cleaner.Run(ctx, cleanupInterval) })
	wg.Wait()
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
