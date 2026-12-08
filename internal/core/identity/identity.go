package identity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// ErrInvalidCredentials 表示帳號不存在、沒有本地密碼，或密碼錯誤。
// 三種情況不區分，避免透露帳號是否存在。
var ErrInvalidCredentials = errors.New("invalid username or password")

// ErrUnknownActor 表示寫入方法的 actor 不是存在的使用者，例如操作期間 actor 被刪除。
// 這不是請求內容的錯誤，API 層應視為驗證失效處理，而不是 400。
var ErrUnknownActor = errors.New("actor is not an existing user")

// Service 存取使用者、組織與團隊。可以同時在多個 goroutine 中使用。
//
// 寫入的方法接受 actor：執行操作的使用者 id，寫入 created_by／modified_by；
// nil 表示系統（例如 CLI）。actor 必須是存在的使用者，否則回傳 ErrUnknownActor。
type Service struct {
	conn   db.DBTX
	q      *db.Queries
	hasher *password.Hasher
	logger *slog.Logger

	// dummy 是沒有可驗證的密碼時用來消耗相同時間的雜湊（ADR 0023）。
	dummy func() (string, error)
	// malformed 記錄已經記過 log 的格式錯誤雜湊（user id → 雜湊），同一筆只記一次。
	// WithTx 的複本共用同一份。
	malformed *sync.Map
}

// New 建立 Service。conn 可以是連線池或交易；logger 為 nil 時不輸出。
func New(conn db.DBTX, hasher *password.Hasher, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &Service{conn: conn, q: db.New(conn), hasher: hasher, logger: logger, malformed: &sync.Map{}}
	s.dummy = sync.OnceValues(func() (string, error) {
		return hasher.Hash(context.Background(), "playcue-dummy-password")
	})
	return s
}

// WithTx 回傳在交易 tx 中執行的 Service，共用同一個 Hasher。
func (s *Service) WithTx(tx pgx.Tx) *Service {
	c := *s
	c.conn = tx
	c.q = s.q.WithTx(tx)
	return &c
}

// list 執行列表查詢。
func list[T any](ctx context.Context, conn db.DBTX, schema *query.Schema, q *query.Query, columns string, limit, offset int) ([]T, error) {
	if q.Schema() != schema {
		return nil, fmt.Errorf("query is for %s, not %s", q.Schema().Model, schema.Model)
	}
	return store.List[T](ctx, conn, q, columns, limit, offset)
}

// get 以 id 查詢一個物件。
func get[T any](ctx context.Context, conn db.DBTX, schema *query.Schema, columns string, id int64) (T, error) {
	q := query.New(schema)
	q.And(schema.Eq("id", id))
	items, err := store.List[T](ctx, conn, q, columns, 1, 0)
	if err != nil {
		var zero T
		return zero, err
	}
	if len(items) == 0 {
		var zero T
		return zero, core.ErrNotFound
	}
	return items[0], nil
}

// count 回傳符合查詢的筆數。
func count(ctx context.Context, conn db.DBTX, schema *query.Schema, q *query.Query) (int64, error) {
	if q.Schema() != schema {
		return 0, fmt.Errorf("query is for %s, not %s", q.Schema().Model, schema.Model)
	}
	return store.Count(ctx, conn, q)
}

// notFound 把「沒有資料列」轉成 core.ErrNotFound。
func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrNotFound
	}
	return err
}

// affected 依受影響的列數判斷物件是否存在。
func affected(n int64, err error) error {
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// constraintErrors 以 constraint 名稱為 key，產生違反時回傳的驗證錯誤。
// 每次呼叫都產生新的錯誤，呼叫端可以再加上其他錯誤，不會影響其他請求。
type constraintErrors map[string]func() *core.ValidationError

// constraintError 把唯一性與外鍵的違反轉成驗證錯誤，created_by／modified_by 的外鍵
// 違反轉成 ErrUnknownActor，其他錯誤原樣回傳。
func constraintError(err error, errs constraintErrors) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		if pgErr.Code == "23503" && isActorConstraint(pgErr.ConstraintName) {
			return fmt.Errorf("%w (%s)", ErrUnknownActor, pgErr.ConstraintName)
		}
		switch pgErr.Code {
		case "23505", "23503": // unique_violation、foreign_key_violation
			if newErr, ok := errs[pgErr.ConstraintName]; ok {
				return newErr()
			}
		}
	}
	return err
}

// actorConstraints 是 created_by_id／modified_by_id 指向 users 的外鍵名稱。
// 名稱由 PostgreSQL 產生（migration 00003），不以字尾判斷，避免名稱被截短或
// 名稱相似的其他外鍵造成誤判；TestActorConstraints 從資料庫核對這份清單。
var actorConstraints = map[string]bool{
	"users_created_by_id_fkey":          true,
	"users_modified_by_id_fkey":         true,
	"organizations_created_by_id_fkey":  true,
	"organizations_modified_by_id_fkey": true,
	"teams_created_by_id_fkey":          true,
	"teams_modified_by_id_fkey":         true,
}

// isActorConstraint 回傳 constraint 是否為 created_by_id／modified_by_id 的外鍵。
func isActorConstraint(name string) bool { return actorConstraints[name] }
