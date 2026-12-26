package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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
//
// timestamptz 一律讀成 UTC 的 time.Time（不依主機的時區），API 輸出的時間
// 因此與 AWX 相同，以 Z 結尾（#75）；session 的時區（timezone）也預設為 UTC。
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
	// session 的時區固定為 UTC（同 Django 的 USE_TZ），時間轉成文字（篩選的
	// contains、startswith 等）與 API 輸出的格式一致，日期的計算也不受 DST 影響。
	// 連線字串指定時保留。
	if _, ok := cfg.ConnConfig.RuntimeParams["timezone"]; !ok {
		cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	}
	cfg.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		scanUTC(conn.TypeMap())
		return nil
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

// scanUTC 讓 timestamptz 讀成 UTC 的 time.Time。pgx 預設使用 time.Local。
//
// pgx 預設的 _timestamptz 固定指向預設的 timestamptz codec，掃描到
// []pgtype.Timestamptz 時不會經過這裡註冊的 codec，所以陣列也要註冊。
func scanUTC(m *pgtype.Map) {
	tstz := &pgtype.Type{
		Name:  "timestamptz",
		OID:   pgtype.TimestamptzOID,
		Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
	}
	m.RegisterType(tstz)
	m.RegisterType(&pgtype.Type{
		Name:  "_timestamptz",
		OID:   pgtype.TimestamptzArrayOID,
		Codec: &pgtype.ArrayCodec{ElementType: tstz},
	})
}

// Connect 以連線池的設定建立一條不屬於連線池的連線，給 session 層級的 advisory lock 與 LISTEN
// 使用（ADR 0042），由呼叫端關閉。
//
// 伺服器端在約 25 秒內發現對方消失並結束連線（釋放鎖）；系統預設的 keepalive 要兩小時以上。
func Connect(ctx context.Context, pool *pgxpool.Pool) (*pgx.Conn, error) {
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	// 連線之後才設定：有些連線代理不接受這些啟動參數。
	if _, err := conn.Exec(ctx, `SELECT set_config('tcp_keepalives_idle', '10', false),
		set_config('tcp_keepalives_interval', '5', false),
		set_config('tcp_keepalives_count', '3', false),
		set_config('tcp_user_timeout', '25000', false)`); err != nil {
		CloseConn(ctx, conn)
		return nil, fmt.Errorf("set TCP keepalive: %w", err)
	}
	return conn, nil
}

// CloseConn 關閉 Connect 建立的連線。ctx 已取消時仍會通知伺服器結束連線，最多等 5 秒。
func CloseConn(ctx context.Context, conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}
