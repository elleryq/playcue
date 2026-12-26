package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/alecthomas/kong"
)

// CLI 定義所有子指令與共用旗標。設定項的旗標名稱、環境變數、預設值與說明
// 都集中在 struct tag 中（見 ADR 0016、0017）。
type CLI struct {
	Globals

	Serve   ServeCmd   `cmd:"" help:"Run the Playcue server."`
	Migrate MigrateCmd `cmd:"" help:"Apply database migrations."`
	User    UserCmd    `cmd:"" help:"Manage users."`
	Secret  SecretCmd  `cmd:"" help:"Manage encrypted secrets."`
	Version VersionCmd `cmd:"" help:"Print version information."`
}

// Globals 是所有子指令共用的設定。
type Globals struct {
	Config    kong.ConfigFlag `help:"Path to a YAML configuration file." env:"PLAYCUE_CONFIG" type:"path" placeholder:"FILE"`
	LogLevel  string          `help:"Log level (${enum})." env:"PLAYCUE_LOG_LEVEL" enum:"debug,info,warn,error" default:"info"`
	LogFormat string          `help:"Log format (${enum})." env:"PLAYCUE_LOG_FORMAT" enum:"json,text" default:"json"`

	DatabaseURL string `help:"PostgreSQL connection string (URL or key=value). Can also be read from the file named by $PLAYCUE_DATABASE_URL_FILE." env:"PLAYCUE_DATABASE_URL" placeholder:"URL"`
	// 金鑰放在命令列會出現在行程列表中，說明中建議改用環境變數或檔案。
	EncryptionKeys string `help:"Keys that encrypt secrets in the database: base64-encoded 32 byte keys separated by whitespace or commas. The first one encrypts, the others only decrypt. Required by serve. Prefer $PLAYCUE_ENCRYPTION_KEYS or $PLAYCUE_ENCRYPTION_KEYS_FILE: a key on the command line is visible to other users." env:"PLAYCUE_ENCRYPTION_KEYS" placeholder:"KEYS"`
}

// parse 解析命令列參數，並依旗標、環境變數、設定檔、預設值的優先順序合併設定。
func parse(cli *CLI, args []string, options ...kong.Option) (*kong.Context, error) {
	options = append([]kong.Option{
		kong.Name("playcue"),
		kong.Description("A lightweight, AWX API compatible Ansible automation controller."),
		kong.UsageOnError(),
		kong.Configuration(yamlLoader),
		kong.Resolvers(fileEnvResolver()),
	}, options...)
	parser, err := kong.New(cli, options...)
	if err != nil {
		return nil, err
	}
	return parser.Parse(args)
}

// newLogger 依設定建立 slog.Logger（見 ADR 0018）。
func (g *Globals) newLogger(w io.Writer) (*slog.Logger, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(g.LogLevel)); err != nil {
		return nil, fmt.Errorf("invalid log level %q: %w", g.LogLevel, err)
	}
	opts := &slog.HandlerOptions{Level: level}
	switch strings.ToLower(g.LogFormat) {
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	default:
		return nil, fmt.Errorf("invalid log format %q", g.LogFormat)
	}
}
