package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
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

func TestServeStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := ServeCmd{Role: RoleAll}
	if err := cmd.run(ctx, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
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
