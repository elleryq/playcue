package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/alecthomas/kong"
	kongyaml "github.com/alecthomas/kong-yaml"
)

// CLI 定義所有子指令與共用旗標。設定項的旗標名稱、環境變數、預設值與說明
// 都集中在 struct tag 中（見 ADR 0016、0017）。
type CLI struct {
	Globals

	Serve   ServeCmd   `cmd:"" help:"Run the Playcue server."`
	Migrate MigrateCmd `cmd:"" help:"Apply database migrations."`
	Version VersionCmd `cmd:"" help:"Print version information."`
}

// Globals 是所有子指令共用的設定。
type Globals struct {
	Config    kong.ConfigFlag `help:"Path to a YAML configuration file." env:"PLAYCUE_CONFIG" type:"path" placeholder:"FILE"`
	LogLevel  string          `help:"Log level (${enum})." env:"PLAYCUE_LOG_LEVEL" enum:"debug,info,warn,error" default:"info"`
	LogFormat string          `help:"Log format (${enum})." env:"PLAYCUE_LOG_FORMAT" enum:"json,text" default:"json"`
}

// parse 解析命令列參數，並依旗標、環境變數、設定檔、預設值的優先順序合併設定。
func parse(cli *CLI, args []string, options ...kong.Option) (*kong.Context, error) {
	options = append([]kong.Option{
		kong.Name("playcue"),
		kong.Description("A lightweight, AWX API compatible Ansible automation controller."),
		kong.UsageOnError(),
		kong.Configuration(yamlLoader),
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

// yamlLoader 載入 YAML 設定檔。kong 會讓設定檔蓋過環境變數，與 ADR 0016 的
// 優先順序相反，因此旗標的環境變數有設定時，設定檔不提供該旗標的值。
func yamlLoader(r io.Reader) (kong.Resolver, error) {
	resolver, err := kongyaml.Loader(r)
	if err != nil {
		return nil, err
	}
	return kong.ResolverFunc(func(ctx *kong.Context, parent *kong.Path, flag *kong.Flag) (any, error) {
		for _, env := range flag.Envs {
			if _, ok := os.LookupEnv(env); ok {
				return nil, nil
			}
		}
		return resolver.Resolve(ctx, parent, flag)
	}), nil
}
