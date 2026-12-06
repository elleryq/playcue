package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

func mustParse(t *testing.T, args ...string) (*CLI, *kong.Context) {
	t.Helper()
	var cli CLI
	ctx, err := parse(&cli, args, kong.Exit(func(int) { t.Fatalf("unexpected exit for %v", args) }))
	if err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	return &cli, ctx
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "playcue.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestServeDefaults(t *testing.T) {
	cli, ctx := mustParse(t, "serve")
	if got := ctx.Command(); got != "serve" {
		t.Errorf("command = %q, want serve", got)
	}
	if cli.Serve.Role != RoleAll {
		t.Errorf("role = %q, want %q", cli.Serve.Role, RoleAll)
	}
	if cli.LogLevel != "info" || cli.LogFormat != "json" {
		t.Errorf("log = %q/%q, want info/json", cli.LogLevel, cli.LogFormat)
	}
}

func TestServeRejectsUnknownRole(t *testing.T) {
	var cli CLI
	_, err := parse(&cli, []string{"serve", "--role", "scheduler"}, kong.Exit(func(int) {}), kong.Writers(&bytes.Buffer{}, &bytes.Buffer{}))
	if err == nil {
		t.Fatal("expected error for unknown role")
	}
}

// 優先順序：旗標 > 環境變數 > 設定檔 > 預設值（見 ADR 0016）。
func TestConfigPrecedence(t *testing.T) {
	config := writeConfig(t, "log-level: warn\nserve:\n  role: worker\n")

	t.Run("config file", func(t *testing.T) {
		cli, _ := mustParse(t, "--config", config, "serve")
		if cli.Serve.Role != RoleWorker || cli.LogLevel != "warn" {
			t.Errorf("got role=%q level=%q, want worker/warn", cli.Serve.Role, cli.LogLevel)
		}
	})

	t.Run("env over config file", func(t *testing.T) {
		t.Setenv("PLAYCUE_ROLE", RoleAPI)
		cli, _ := mustParse(t, "--config", config, "serve")
		if cli.Serve.Role != RoleAPI {
			t.Errorf("role = %q, want %q", cli.Serve.Role, RoleAPI)
		}
	})

	t.Run("flag over env", func(t *testing.T) {
		t.Setenv("PLAYCUE_ROLE", RoleAPI)
		cli, _ := mustParse(t, "--config", config, "serve", "--role", RoleAll)
		if cli.Serve.Role != RoleAll {
			t.Errorf("role = %q, want %q", cli.Serve.Role, RoleAll)
		}
	})

	t.Run("config file from env", func(t *testing.T) {
		t.Setenv("PLAYCUE_CONFIG", config)
		cli, _ := mustParse(t, "serve")
		if cli.Serve.Role != RoleWorker {
			t.Errorf("role = %q, want %q", cli.Serve.Role, RoleWorker)
		}
	})
}

func TestNewLogger(t *testing.T) {
	var buf bytes.Buffer
	g := Globals{LogLevel: "warn", LogFormat: "text"}
	logger, err := g.newLogger(&buf)
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("hidden")
	logger.Warn("shown")
	if out := buf.String(); strings.Contains(out, "hidden") || !strings.Contains(out, "msg=shown") {
		t.Errorf("unexpected log output: %q", out)
	}
}

// serveHTTP 提供服務，ctx 取消後停止並回傳 nil。
func TestServeHTTPStopsOnCancel(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, ln, handler, slog.New(slog.DiscardHandler)) }()

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d", resp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNodeName(t *testing.T) {
	if got, _ := (&ServeCmd{NodeName: "node-1"}).nodeName(); got != "node-1" {
		t.Errorf("node name = %q, want node-1", got)
	}
	host, _ := os.Hostname()
	if got, _ := (&ServeCmd{}).nodeName(); got != host {
		t.Errorf("node name = %q, want hostname %q", got, host)
	}
}

func TestPrintVersion(t *testing.T) {
	var buf bytes.Buffer
	if err := printVersion(&buf); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(buf.String(), "playcue ") {
		t.Errorf("unexpected output: %q", buf.String())
	}
}

func TestDatabaseURLFromFile(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "database-url")
	if err := os.WriteFile(secret, []byte("postgres://u:p@db/playcue\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("file env", func(t *testing.T) {
		t.Setenv("PLAYCUE_DATABASE_URL_FILE", secret)
		cli, _ := mustParse(t, "migrate")
		if want := "postgres://u:p@db/playcue"; cli.DatabaseURL != want {
			t.Errorf("database URL = %q, want %q", cli.DatabaseURL, want)
		}
	})

	t.Run("file env over config file", func(t *testing.T) {
		config := writeConfig(t, "database-url: postgres://from-config/db\n")
		t.Setenv("PLAYCUE_DATABASE_URL_FILE", secret)
		cli, _ := mustParse(t, "--config", config, "migrate")
		if want := "postgres://u:p@db/playcue"; cli.DatabaseURL != want {
			t.Errorf("database URL = %q, want %q", cli.DatabaseURL, want)
		}
	})

	t.Run("flag over file env", func(t *testing.T) {
		t.Setenv("PLAYCUE_DATABASE_URL_FILE", secret)
		cli, _ := mustParse(t, "--database-url", "postgres://from-flag/db", "migrate")
		if want := "postgres://from-flag/db"; cli.DatabaseURL != want {
			t.Errorf("database URL = %q, want %q", cli.DatabaseURL, want)
		}
	})

	t.Run("both env and file env", func(t *testing.T) {
		t.Setenv("PLAYCUE_DATABASE_URL", "postgres://from-env/db")
		t.Setenv("PLAYCUE_DATABASE_URL_FILE", secret)
		var cli CLI
		_, err := parse(&cli, []string{"migrate"}, kong.Exit(func(int) {}), kong.Writers(&bytes.Buffer{}, &bytes.Buffer{}))
		if err == nil || !strings.Contains(err.Error(), "both PLAYCUE_DATABASE_URL and PLAYCUE_DATABASE_URL_FILE") {
			t.Errorf("err = %v, want conflict error", err)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		t.Setenv("PLAYCUE_DATABASE_URL_FILE", filepath.Join(t.TempDir(), "missing"))
		var cli CLI
		_, err := parse(&cli, []string{"migrate"}, kong.Exit(func(int) {}), kong.Writers(&bytes.Buffer{}, &bytes.Buffer{}))
		if err == nil {
			t.Error("expected error for missing file")
		}
	})
}

func TestMigrateCmd(t *testing.T) {
	dsn := storetest.NewDatabase(t)
	logger := slog.New(slog.DiscardHandler)
	g := &Globals{DatabaseURL: dsn}
	if err := (&MigrateCmd{}).Run(g, logger); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateRequiresDatabaseURL(t *testing.T) {
	err := (&MigrateCmd{}).Run(&Globals{}, slog.New(slog.DiscardHandler))
	if !errors.Is(err, store.ErrNoDatabaseURL) {
		t.Errorf("err = %v, want ErrNoDatabaseURL", err)
	}
}
