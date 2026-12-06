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

// ServeCmd 啟動 Playcue 伺服器。
type ServeCmd struct {
	Role     string `help:"Process role (${enum})." env:"PLAYCUE_ROLE" enum:"api,worker,all" default:"all"`
	Listen   string `help:"HTTP listen address for the api role." env:"PLAYCUE_LISTEN" default:":8080" placeholder:"ADDR"`
	NodeName string `help:"Node name reported by the API (default: hostname)." env:"PLAYCUE_NODE_NAME" placeholder:"NAME"`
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

	pool, err := store.Open(ctx, g.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	// serve 不自動執行 migration（見 ADR 0020）。
	if err := store.CheckMigrations(ctx, pool); err != nil {
		return err
	}

	if c.Role == RoleWorker {
		// TODO: 啟動 worker 元件。
		<-ctx.Done()
		logger.Info("shutting down")
		return nil
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", c.Listen, err)
	}
	handler := api.NewHandler(api.Options{
		Version:  resolveVersion(),
		Node:     node,
		Settings: settings.NewStore(settings.NewDefaultRegistry(), pool, logger),
		Logger:   logger,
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
