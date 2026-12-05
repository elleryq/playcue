package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// applicationName 會出現在 pg_stat_activity，方便辨識連線來源。
const applicationName = "playcue"

// ErrNoDatabaseURL 表示沒有設定資料庫連線字串。
var ErrNoDatabaseURL = errors.New("database URL is not set")

// Open 依連線字串建立連線池，並確認可以連上資料庫。
//
// 連線字串可以是 URL（postgres://...）或 key=value 格式，並可用 pgxpool 的
// 參數調整連線池，例如 pool_max_conns。回傳的錯誤不會包含密碼。
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	if url == "" {
		return nil, ErrNoDatabaseURL
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	if _, ok := cfg.ConnConfig.RuntimeParams["application_name"]; !ok {
		cfg.ConnConfig.RuntimeParams["application_name"] = applicationName
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create connection pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return pool, nil
}
