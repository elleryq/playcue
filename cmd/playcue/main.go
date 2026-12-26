// playcue 是 Playcue 唯一的執行檔，以子指令提供各種功能。
package main

import (
	"os"

	"github.com/alecthomas/kong"

	"github.com/elleryq/playcue/internal/core/project"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == project.HelperCommand {
		os.Exit(project.Helper(os.Stdin, os.Stdout))
	}
	var cli CLI
	ctx, err := parse(&cli, os.Args[1:], kong.Exit(os.Exit))
	if err != nil {
		// parse 已在錯誤時印出訊息並結束，這裡只是保險。
		os.Exit(2)
	}
	logger, err := cli.newLogger(os.Stderr)
	ctx.FatalIfErrorf(err)
	ctx.FatalIfErrorf(ctx.Run(&cli.Globals, logger))
}
