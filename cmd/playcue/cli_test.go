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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/kong"

	"github.com/elleryq/playcue/internal/scheduler"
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

// session cookie 預設帶 Secure，可以用旗標或環境變數關閉（ADR 0024）。
func TestSessionCookieSecure(t *testing.T) {
	if cli, _ := mustParse(t, "serve"); !cli.Serve.SessionCookieSecure {
		t.Error("default SessionCookieSecure = false, want true")
	}
	for _, args := range [][]string{{"serve", "--no-session-cookie-secure"}, {"serve", "--session-cookie-secure=false"}} {
		if cli, _ := mustParse(t, args...); cli.Serve.SessionCookieSecure {
			t.Errorf("%v: SessionCookieSecure = true", args)
		}
	}
	t.Setenv("PLAYCUE_SESSION_COOKIE_SECURE", "false")
	if cli, _ := mustParse(t, "serve"); cli.Serve.SessionCookieSecure {
		t.Error("PLAYCUE_SESSION_COOKIE_SECURE=false: SessionCookieSecure = true")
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

// ctx 取消後，進行中的 request 仍能完成（context 不會被取消），之後 serveHTTP 回傳 nil。
func TestServeHTTPGracefulShutdown(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	ctxErr := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		ctxErr <- r.Context().Err()
		_, _ = w.Write([]byte("ok"))
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, ln, handler, slog.New(slog.DiscardHandler)) }()

	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		status int
		err    error
	}
	resc := make(chan result, 1)
	go func() {
		resp, err := client.Do(req)
		if err != nil {
			resc <- result{err: err}
			return
		}
		_ = resp.Body.Close()
		resc <- result{status: resp.StatusCode}
	}()

	<-started
	cancel() // 模擬收到 SIGTERM
	close(release)

	res := <-resc
	if res.err != nil {
		t.Fatalf("request failed during shutdown: %v", res.err)
	}
	if res.status != http.StatusOK {
		t.Errorf("status = %d, want 200", res.status)
	}
	if err := <-ctxErr; err != nil {
		t.Errorf("request context canceled during shutdown: %v", err)
	}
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

func TestMeshConfig(t *testing.T) {
	cli, _ := mustParse(t, "serve")
	if cli.Serve.Mesh.enabled() {
		t.Errorf("mesh enabled by default: %+v", cli.Serve.Mesh)
	}
	// 路徑的環境變數以 _FILE 結尾，不可以被當作「從檔案讀取值」。
	t.Setenv("PLAYCUE_RECEPTOR_KEY_FILE", "/nonexistent/node.key")
	t.Setenv("PLAYCUE_RECEPTOR_PEERS", "hop1:27199,hop2:27199")
	t.Setenv("PLAYCUE_EXECUTION_NODES", "exec1=5,exec2")
	cli, _ = mustParse(t, "serve")
	m := cli.Serve.Mesh
	nodes, err := m.nodes()
	want := []scheduler.Node{{Name: "exec1", Capacity: 5}, {Name: "exec2"}}
	if err != nil || !m.enabled() || m.Key != "/nonexistent/node.key" || len(m.Peers) != 2 || !slices.Equal(nodes, want) {
		t.Errorf("mesh = %+v, nodes = %v, %v", m, nodes, err)
	}
	for _, bad := range [][]string{nil, {"a", "a=1"}, {"a=x"}} {
		if _, err := (&MeshConfig{Nodes: bad}).nodes(); err == nil {
			t.Errorf("nodes(%v) succeeded", bad)
		}
	}
}
