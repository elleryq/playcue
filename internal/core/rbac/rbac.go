package rbac

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// ErrManagedRole 表示要修改或刪除內建角色。訊息同 DAB；DRF 以字串的 ValidationError
// 回應（400，內容是只有這個訊息的陣列），由 API 層處理。
var ErrManagedRole = errors.New("Role is managed by the system") //nolint:staticcheck // 訊息沿用 DAB，首字大寫

// Service 存取 role definition 與角色指派，並計算權限。可以同時在多個 goroutine 中使用。
//
// 寫入的方法接受 actor：執行操作的使用者 id，寫入 created_by／modified_by；nil 表示系統。
// actor 不是存在的使用者時回傳 core.ErrUnknownActor。
type Service struct {
	conn     Conn
	q        *db.Queries
	settings *settings.Store
	// pinned 是 PinSettings 讀好的設定；nil 時每次從 settings 讀取。
	pinned map[string]bool
}

// policySettings 是權限計算讀取的執行期設定。
var policySettings = []string{"ORG_ADMINS_CAN_SEE_ALL_USERS", "MANAGE_ORGANIZATION_AUTH"}

// Conn 是 Service 使用的連線：*pgxpool.Pool 或 pgx.Tx（在交易中時以 savepoint 處理需要交易的操作）。
type Conn interface {
	db.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// New 建立 Service。conn 可以是連線池或交易；settings 提供 ORG_ADMINS_CAN_SEE_ALL_USERS
// 與 MANAGE_ORGANIZATION_AUTH。
func New(conn Conn, s *settings.Store) *Service {
	return &Service{conn: conn, q: db.New(conn), settings: s}
}

// PinSettings 回傳先讀好權限計算所需設定的 Service，之後不再讀取設定，給 WithTx 使用。
// 只給單一請求使用，不要保存：之後修改的設定不會反映在回傳的 Service 中。
func (s *Service) PinSettings(ctx context.Context) (*Service, error) {
	pinned := map[string]bool{}
	for _, key := range policySettings {
		v, err := s.settings.Bool(ctx, key)
		if err != nil {
			return nil, err
		}
		pinned[key] = v
	}
	c := *s
	c.pinned = pinned
	return &c, nil
}

// WithTx 回傳在交易 tx 中執行的 Service，例如在鎖住物件後重新檢查權限。
//
// settings.Store 以連線池讀取設定；交易占著一條連線（可能還鎖著資料列）時再向連線池要連線，
// 同時進入交易的請求多到用完連線池時會互相等待而卡住。所以 s 必須先以 PinSettings
// 在交易外讀好設定，否則 panic。
func (s *Service) WithTx(tx pgx.Tx) *Service {
	if s.pinned == nil {
		panic("rbac: WithTx without PinSettings")
	}
	c := *s
	c.conn = tx
	c.q = s.q.WithTx(tx)
	return &c
}

// setting 回傳權限計算所需的設定。
func (s *Service) setting(ctx context.Context, key string) (bool, error) {
	if s.pinned != nil {
		v, ok := s.pinned[key]
		if !ok {
			// 程式錯誤（新增讀取的設定沒有加進 policySettings）；回傳錯誤讓 API 回 500，
			// 不在請求中 panic。TestPinnedSettingsCoverAllReads 檢查所有讀設定的方法。
			return false, fmt.Errorf("rbac: setting %s is not in policySettings", key)
		}
		return v, nil
	}
	return s.settings.Bool(ctx, key)
}

// inTx 在交易中執行 fn；fn 回傳錯誤時 rollback。
func (s *Service) inTx(ctx context.Context, fn func(tx pgx.Tx, q *db.Queries) error) error {
	return pgx.BeginFunc(ctx, s.conn, func(tx pgx.Tx) error { return fn(tx, s.q.WithTx(tx)) })
}

// Object 是 RBAC 的物件：資源類型與 id。
type Object struct {
	Type string
	ID   int64
}

func (o Object) String() string { return o.Type + ":" + strconv.FormatInt(o.ID, 10) }

// list 執行列表查詢。
func list[T any](ctx context.Context, conn db.DBTX, schema *query.Schema, q *query.Query, columns string, limit, offset int) ([]T, error) {
	if q.Schema() != schema {
		return nil, fmt.Errorf("query is for %s, not %s", q.Schema().Model, schema.Model)
	}
	return store.List[T](ctx, conn, q, columns, limit, offset)
}

// count 回傳符合查詢的筆數。
func count(ctx context.Context, conn db.DBTX, schema *query.Schema, q *query.Query) (int64, error) {
	if q.Schema() != schema {
		return 0, fmt.Errorf("query is for %s, not %s", q.Schema().Model, schema.Model)
	}
	return store.Count(ctx, conn, q)
}

// get 以 id 查詢一個物件；不存在時回傳 core.ErrNotFound。
func get[T any](ctx context.Context, conn db.DBTX, schema *query.Schema, columns string, id int64) (T, error) {
	q := query.New(schema)
	q.And(schema.Eq("id", id))
	items, err := store.List[T](ctx, conn, q, columns, 1, 0)
	if err != nil || len(items) == 0 {
		var zero T
		if err == nil {
			err = core.ErrNotFound
		}
		return zero, err
	}
	return items[0], nil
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

// constraintError 把唯一性與外鍵的違反轉成 errs 中對應的驗證錯誤，created_by／modified_by
// 的外鍵違反轉成 core.ErrUnknownActor，其他錯誤原樣回傳。
func constraintError(err error, errs map[string]func() *core.ValidationError) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		if pgErr.Code == "23503" && core.IsActorConstraint(pgErr.ConstraintName) {
			return fmt.Errorf("%w (%s)", core.ErrUnknownActor, pgErr.ConstraintName)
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

// invalidPK 是關聯物件不存在時的訊息，同 DRF 的 PrimaryKeyRelatedField。
func invalidPK(id int64) string {
	return fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id)
}
