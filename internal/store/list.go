package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/db"
)

// List 執行列表查詢，回傳一頁的資料。columns 是 SELECT 的欄位，以 {t} 代表資料表別名；
// 每一列依欄位名稱對應到 T（pgx.RowToStructByName：db tag 或欄位名稱）。
// limit 小於 0 表示不限制筆數。
//
// 查詢參數造成的錯誤（例如不正確的正規表示式）回傳 *query.Error。
func List[T any](ctx context.Context, conn db.DBTX, q *query.Query, columns string, limit, offset int) ([]T, error) {
	sql, args := q.Select(columns, limit, offset)
	rows, err := conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, listError(err)
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByName[T])
	if err != nil {
		return nil, listError(err)
	}
	return items, nil
}

// Count 回傳符合列表查詢的筆數。錯誤同 List。
func Count(ctx context.Context, conn db.DBTX, q *query.Query) (int64, error) {
	sql, args := q.Count()
	var n int64
	if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		return 0, listError(err)
	}
	return n, nil
}

// listError 把查詢參數造成的資料庫錯誤轉成 *query.Error（400），其他錯誤原樣回傳。
func listError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case "2201B", // invalid_regular_expression
			"22003", // numeric_value_out_of_range：值超出欄位型別的範圍
			"22021": // character_not_in_repertoire
			return &query.Error{Detail: pgErr.Message}
		}
	}
	return err
}
