package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/alecthomas/kong"
	kongyaml "github.com/alecthomas/kong-yaml"
)

// fileEnvSuffix 是從檔案讀取值的環境變數後綴，例如 PLAYCUE_DATABASE_URL_FILE
// （見 ADR 0016），方便搭配 Kubernetes Secret 與 docker／podman secret。
const fileEnvSuffix = "_FILE"

// fileEnvResolver 處理 <ENV>_FILE 環境變數：讀取它指定的檔案，作為旗標的值。
//
// kong 把環境變數當成預設值，再由 resolver 覆蓋，因此 <ENV> 與 <ENV>_FILE
// 同時設定時無法判斷該用哪一個，視為錯誤。
func fileEnvResolver() kong.Resolver {
	return kong.ResolverFunc(func(_ *kong.Context, _ *kong.Path, flag *kong.Flag) (any, error) {
		for _, env := range flag.Envs {
			path, ok := os.LookupEnv(env + fileEnvSuffix)
			if !ok {
				continue
			}
			if _, ok := os.LookupEnv(env); ok {
				return nil, fmt.Errorf("both %s and %s%s are set", env, env, fileEnvSuffix)
			}
			data, err := os.ReadFile(path) //nolint:gosec // 檔案路徑由部署者指定
			if err != nil {
				return nil, fmt.Errorf("read %s%s: %w", env, fileEnvSuffix, err)
			}
			// secret 檔案常以換行結尾。
			return strings.TrimRight(string(data), "\r\n"), nil
		}
		return nil, nil
	})
}

// envIsSet 回傳旗標的環境變數（含 _FILE）是否有設定。
func envIsSet(flag *kong.Flag) bool {
	for _, env := range flag.Envs {
		if _, ok := os.LookupEnv(env); ok {
			return true
		}
		if _, ok := os.LookupEnv(env + fileEnvSuffix); ok {
			return true
		}
	}
	return false
}

// yamlLoader 載入 YAML 設定檔。kong 會讓設定檔蓋過環境變數，與 ADR 0016 的
// 優先順序相反，因此旗標的環境變數有設定時，設定檔不提供該旗標的值。
func yamlLoader(r io.Reader) (kong.Resolver, error) {
	resolver, err := kongyaml.Loader(r)
	if err != nil {
		return nil, err
	}
	return kong.ResolverFunc(func(ctx *kong.Context, parent *kong.Path, flag *kong.Flag) (any, error) {
		if envIsSet(flag) {
			return nil, nil
		}
		return resolver.Resolve(ctx, parent, flag)
	}), nil
}
