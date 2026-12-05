package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
)

// version 於建置時以 -ldflags "-X main.version=..." 設定。
var version = ""

// VersionCmd 印出版本資訊。
type VersionCmd struct{}

// Run 執行 version 子指令。
func (c *VersionCmd) Run(_ *Globals, _ *slog.Logger) error {
	return printVersion(os.Stdout)
}

func printVersion(w io.Writer) error {
	_, err := fmt.Fprintf(w, "playcue %s (%s, %s/%s)\n", resolveVersion(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return err
}

// resolveVersion 優先使用建置時注入的版本，其次是 module 版本或 VCS revision。
func resolveVersion() string {
	if version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	var revision, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if revision == "" {
		return "devel"
	}
	revision = revision[:min(len(revision), 12)]
	if modified == "true" {
		revision += "-dirty"
	}
	return "devel-" + revision
}
