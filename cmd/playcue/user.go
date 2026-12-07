package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/store"
)

// UserCmd 管理使用者。
type UserCmd struct {
	Create UserCreateCmd `cmd:"" help:"Create a user, for example the first superuser."`
}

// UserCreateCmd 建立使用者。和 migrate 一樣是一次性的指令，serve 不會自動建立使用者。
type UserCreateCmd struct {
	Username  string `help:"Username." required:"" placeholder:"NAME"`
	Email     string `help:"Email address." placeholder:"EMAIL"`
	FirstName string `help:"First name." placeholder:"NAME"`
	LastName  string `help:"Last name." placeholder:"NAME"`
	Superuser bool   `help:"Make the user a superuser."`
	// 密碼放在命令列會出現在行程列表中，說明中建議改用環境變數或檔案。
	Password string `help:"Password. Prefer $PLAYCUE_USER_PASSWORD or $PLAYCUE_USER_PASSWORD_FILE: a password on the command line is visible to other users." env:"PLAYCUE_USER_PASSWORD" placeholder:"PASSWORD"`
}

// errNoPassword 表示沒有提供密碼。
var errNoPassword = errors.New("a password is required: set $PLAYCUE_USER_PASSWORD, $PLAYCUE_USER_PASSWORD_FILE or --password")

// Run 執行 user create 子指令。
func (c *UserCreateCmd) Run(g *Globals, logger *slog.Logger) error {
	if c.Password == "" {
		return errNoPassword
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := store.Open(ctx, g.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.CheckMigrations(ctx, pool); err != nil {
		return err
	}

	svc := identity.New(pool, password.Default(), logger)
	u, err := svc.CreateUser(ctx, nil, identity.User{
		Username:    c.Username,
		Email:       c.Email,
		FirstName:   c.FirstName,
		LastName:    c.LastName,
		IsSuperuser: c.Superuser,
	}, c.Password)
	if err != nil {
		return fmt.Errorf("create user: %w", err)
	}
	logger.Info("created user", "id", u.ID, "username", u.Username, "superuser", u.IsSuperuser)
	return nil
}
