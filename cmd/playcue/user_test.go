package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

func TestUserCreatePasswordFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAYCUE_USER_PASSWORD_FILE", path)
	cli, ctx := mustParse(t, "user", "create", "--username", "admin", "--superuser")
	if ctx.Command() != "user create" {
		t.Errorf("command = %q", ctx.Command())
	}
	c := cli.User.Create
	if c.Username != "admin" || !c.Superuser || c.Password != "s3cret" {
		t.Errorf("parsed = %+v", c)
	}
}

func TestUserCreateRequiresPassword(t *testing.T) {
	err := (&UserCreateCmd{Username: "admin"}).Run(&Globals{}, slog.New(slog.DiscardHandler))
	if !errors.Is(err, errNoPassword) {
		t.Errorf("err = %v, want errNoPassword", err)
	}
}

func TestUserCreateCmd(t *testing.T) {
	dsn := storetest.NewDatabase(t)
	logger := slog.New(slog.DiscardHandler)
	g := &Globals{DatabaseURL: dsn}
	cmd := &UserCreateCmd{Username: "admin", Email: "admin@example.com", Superuser: true, Password: "s3cret"}

	// schema 不是最新的時候拒絕執行。
	if err := cmd.Run(g, logger); !errors.Is(err, store.ErrPendingMigrations) {
		t.Fatalf("err before migrate = %v, want ErrPendingMigrations", err)
	}
	if err := (&MigrateCmd{}).Run(g, logger); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Run(g, logger); err != nil {
		t.Fatal(err)
	}

	pool, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	u, err := identity.New(pool, password.Default(), nil).Authenticate(t.Context(), "admin", "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	if !u.IsSuperuser || u.Email != "admin@example.com" {
		t.Errorf("user = %+v", u)
	}

	// 同名的使用者已經存在。
	err = cmd.Run(g, logger)
	if _, ok := errors.AsType[*core.ValidationError](err); !ok || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("second run err = %v", err)
	}
}
