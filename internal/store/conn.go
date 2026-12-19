package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store/db"
)

// Conn 是可以開始交易的連線：*pgxpool.Pool 或 pgx.Tx（在交易中時以 savepoint 處理）。
type Conn interface {
	db.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}
