// Package identityapi 是身分資源（使用者、組織、團隊）在 controller API 與 gateway API 共用的
// 讀寫流程（ADR 0028）：發出請求的使用者、created_by／modified_by 的使用者摘要，以及使用者
// 的寫入（交易中鎖住後重新檢查、密碼雜湊、session、Platform Auditor 的指派）與組織、團隊的修改。
//
// 表示、欄位的取值、錯誤訊息與檢查順序由各 API 負責，以檢查函式傳入這裡的流程。
package identityapi

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
)

// DB 是開啟交易的連線（*pgxpool.Pool）。
type DB = store.Conn

// Service 是兩套 API 共用的身分資源讀寫。
type Service struct {
	DB       DB
	Users    *identity.Service
	RBAC     *rbac.Service
	Sessions *auth.Sessions
	Tokens   *auth.Tokens
}

// recheck 在交易中確認發出請求的憑證還有效（auth.Recheck）；actor 要已經鎖住。
func recheck(ctx context.Context, tx pgx.Tx) error {
	return auth.Recheck(ctx, tx, auth.FromContext(ctx).Identity)
}

// CurrentUser 回傳發出請求的使用者。endpoint 已經確認請求通過驗證；沒有驗證時回傳零值。
func CurrentUser(ctx context.Context) identity.User {
	if id := auth.FromContext(ctx).Identity; id != nil {
		return id.User
	}
	return identity.User{}
}

// ActorID 回傳寫入 created_by／modified_by 的使用者 id；沒有驗證時為 nil。
func ActorID(ctx context.Context) *int64 {
	u := CurrentUser(ctx)
	if u.ID == 0 {
		return nil
	}
	return &u.ID
}

// UserSummary 是 summary_fields 中的使用者摘要，AWX 的 SUMMARIZABLE_FK_FIELDS['user'] 與
// django-ansible-base 的 user_summary_fields 相同。經過關聯篩選使用者時可以使用的欄位（identity.UserRef）
// 與它相同，修改時兩邊要一起改（ADR 0036）。
type UserSummary struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

// Common 是物件的 created_by、modified_by 的使用者摘要；使用者不存在（null）時為 nil。
type Common struct {
	CreatedBy, ModifiedBy *UserSummary
}

// Summaries 查詢 ids 中的使用者摘要。
func (s *Service) Summaries(ctx context.Context, ids []int64) (map[int64]*UserSummary, error) {
	out := map[int64]*UserSummary{}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return out, nil
	}
	q := query.New(identity.UserSchema)
	q.And(IDIn(ids))
	users, err := s.Users.ListUsers(ctx, q, -1, 0)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		out[u.ID] = &UserSummary{ID: u.ID, Username: u.Username, FirstName: u.FirstName, LastName: u.LastName}
	}
	return out, nil
}

// WithCommon 為一頁的 n 個物件查詢 created_by、modified_by 的摘要；by 回傳第 i 個物件的兩個欄位。
func (s *Service) WithCommon(ctx context.Context, n int, by func(i int) (created, modified *int64)) ([]Common, error) {
	var ids []int64
	for i := range n {
		c, m := by(i)
		for _, p := range []*int64{c, m} {
			if p != nil {
				ids = append(ids, *p)
			}
		}
	}
	sum, err := s.Summaries(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Common, n)
	for i := range n {
		c, m := by(i)
		if c != nil {
			out[i].CreatedBy = sum[*c]
		}
		if m != nil {
			out[i].ModifiedBy = sum[*m]
		}
	}
	return out, nil
}

// controllerPrefix 是只有 controller API 提供的物件的網址前綴。
const controllerPrefix = "/api/controller/v2/"

// controllerOnly 是 gateway API 沒有提供的物件的路徑。
var controllerOnly = map[string]bool{
	"credentials": true, "inventories": true, "hosts": true, "groups": true, "execution_environments": true,
	"projects": true, "project_updates": true, "job_templates": true, "jobs": true,
}

// ObjectURL 回傳物件的網址，與請求使用相同的前綴；gateway API 沒有提供的物件是 controller API 的網址。
func ObjectURL(c *resource.Context, path string, id int64) string {
	if controllerOnly[path] && strings.HasPrefix(c.Prefix, "/api/gateway/") {
		return (&resource.Context{Prefix: controllerPrefix}).URL(path, id)
	}
	return c.URL(path, id)
}

// IDIn 是 id 在 ids 之中的條件。
func IDIn(ids []int64) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		return t + ".id = ANY (" + arg(ids) + "::bigint[])"
	})
}

// Organizations 以 id 查詢組織，給團隊的 summary_fields 使用。
func (s *Service) Organizations(ctx context.Context, ids []int64) (map[int64]identity.Organization, error) {
	q := query.New(identity.OrganizationSchema)
	q.And(IDIn(ids))
	orgs, err := s.Users.ListOrganizations(ctx, q, -1, 0)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]identity.Organization, len(orgs))
	for _, o := range orgs {
		out[o.ID] = o
	}
	return out, nil
}
