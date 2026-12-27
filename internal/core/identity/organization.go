package identity

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/db"
)

// Organization 是一個組織。
type Organization struct {
	ID          int64  `db:"id"`
	Name        string `db:"name"`
	Description string `db:"description"`
	// MaxHosts 是組織可以管理的主機數上限，0 表示不限制（AWX 的 max_hosts）。
	MaxHosts int32 `db:"max_hosts"`
	// DefaultEnvironmentID 是組織的 job 預設使用的 execution environment（ADR 0050）。
	DefaultEnvironmentID *int64    `db:"default_environment_id"`
	Created              time.Time `db:"created"`
	Modified             time.Time `db:"modified"`
	CreatedByID          *int64    `db:"created_by_id"`
	ModifiedByID         *int64    `db:"modified_by_id"`
}

const organizationColumns = "{t}.id, {t}.name, {t}.description, {t}.max_hosts, {t}.default_environment_id, " +
	"{t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id"

var organizationConstraints = constraintErrors{
	"organizations_name_key": func() *core.ValidationError {
		return core.FieldError("name", "Organization with this Name already exists.")
	},
}

// ListOrganizations 回傳符合查詢（以 OrganizationSchema 組成）的一頁組織。
func (s *Service) ListOrganizations(ctx context.Context, q *query.Query, limit, offset int) ([]Organization, error) {
	return list[Organization](ctx, s.conn, OrganizationSchema, q, organizationColumns, limit, offset)
}

// CountOrganizations 回傳符合查詢的組織數。
func (s *Service) CountOrganizations(ctx context.Context, q *query.Query) (int64, error) {
	return count(ctx, s.conn, OrganizationSchema, q)
}

// GetOrganization 以 id 查詢組織；不存在時回傳 core.ErrNotFound。
func (s *Service) GetOrganization(ctx context.Context, id int64) (Organization, error) {
	return get[Organization](ctx, s.conn, OrganizationSchema, organizationColumns, id)
}

// CreateOrganization 建立組織。o 的 ID 與時間欄位會被忽略。
func (s *Service) CreateOrganization(ctx context.Context, actor *int64, o Organization) (Organization, error) {
	if err := validateOrganization(&o); err != nil {
		return Organization{}, err
	}
	var out Organization
	err := s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		if err := s.ShareDefaultEnvironment(ctx, o.DefaultEnvironmentID); err != nil {
			return err
		}
		row, err := s.q.CreateOrganization(ctx, db.CreateOrganizationParams{
			Name: o.Name, Description: o.Description, MaxHosts: o.MaxHosts, DefaultEnvironmentID: o.DefaultEnvironmentID, ActorID: actor,
		})
		if err != nil {
			return constraintError(err, organizationConstraints)
		}
		out = Organization(row)
		return recordOrganization(ctx, tx, actor, audit.Create, out, organizationAudit.Values(out))
	})
	return out, err
}

// LockOrganization 在交易中（以 WithTx 取得的 Service）鎖住組織並回傳最新的內容，直到交易結束；不存在
// 時回傳 core.ErrNotFound。要同時鎖住使用者時，先鎖組織（ADR 0031）。
func (s *Service) LockOrganization(ctx context.Context, id int64) (Organization, error) {
	row, err := s.q.LockOrganization(ctx, id)
	if err != nil {
		return Organization{}, notFound(err)
	}
	return Organization(row), nil
}

// ShareOrganization 在交易中擋住組織被刪除，直到交易結束，給之後在組織中建立物件時使用。不存在時回傳
// organization 的欄位錯誤。
func (s *Service) ShareOrganization(ctx context.Context, id int64) error {
	_, err := s.q.KeyShareOrganization(ctx, id)
	if err = notFound(err); errors.Is(err, core.ErrNotFound) {
		return core.FieldError("organization", invalidPK(id))
	}
	return err
}

// ShareDefaultEnvironment 在交易中擋住 execution environment 被刪除，直到交易結束，給之後把它設為組織的預設時
// 使用；id 為 nil 時不做任何事。不存在時回傳 default_environment 的欄位錯誤。要同時鎖住組織與使用者時，順序是
// 組織、execution environment、使用者。
func (s *Service) ShareDefaultEnvironment(ctx context.Context, id *int64) error {
	if id == nil {
		return nil
	}
	_, err := s.q.KeyShareExecutionEnvironment(ctx, *id)
	if err = notFound(err); errors.Is(err, core.ErrNotFound) {
		return core.FieldError("default_environment", invalidPK(*id))
	}
	return err
}

// UpdateOrganization 以 o 的內容更新 id 為 o.ID 的組織。不存在時回傳 core.ErrNotFound。修改 DefaultEnvironmentID
// 之前要先呼叫 ShareDefaultEnvironment。
func (s *Service) UpdateOrganization(ctx context.Context, actor *int64, o Organization) (Organization, error) {
	if err := validateOrganization(&o); err != nil {
		return Organization{}, err
	}
	var out Organization
	err := s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		cur, err := s.LockOrganization(ctx, o.ID)
		if err != nil {
			return err
		}
		row, err := s.q.UpdateOrganization(ctx, db.UpdateOrganizationParams{
			ID: o.ID, Name: o.Name, Description: o.Description, MaxHosts: o.MaxHosts, DefaultEnvironmentID: o.DefaultEnvironmentID, ActorID: actor,
		})
		if err != nil {
			return constraintError(notFound(err), organizationConstraints)
		}
		out = Organization(row)
		changes := organizationAudit.Diff(cur, out)
		if len(changes) == 0 {
			return nil
		}
		return recordOrganization(ctx, tx, actor, audit.Update, out, changes)
	})
	return out, err
}

// deleteChildren 是刪除組織時刪除其他套件的物件的函式，只在初始化套件時由 OnDeleteOrganization 加入。
var deleteChildren []func(ctx context.Context, tx pgx.Tx, actor *int64, orgID int64) error

// OnDeleteOrganization 註冊 fn，只能在 init 中呼叫。DeleteOrganization 鎖住組織與它的團隊之後，在同一個
// 交易中呼叫 fn：刪除組織下的物件並記錄。以外鍵 cascade 刪除時不會有稽核紀錄。
func OnDeleteOrganization(fn func(ctx context.Context, tx pgx.Tx, actor *int64, orgID int64) error) {
	deleteChildren = append(deleteChildren, fn)
}

// DeleteOrganization 刪除組織，組織下的團隊與其他物件一併刪除，各有一筆稽核紀錄。不存在時回傳
// core.ErrNotFound。
//
// 先鎖組織、再依 id 的順序鎖它的團隊：鎖住組織後不會有團隊建立在或移到這個組織。刪除會清除其他組織的欄位
// （見 LockOrganizationsForDelete），所以一開始就一起鎖住那些組織。
func (s *Service) DeleteOrganization(ctx context.Context, actor *int64, id int64) error {
	return s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		if _, err := s.q.LockOrganizationsForDelete(ctx, id); err != nil {
			return err
		}
		o, err := s.LockOrganization(ctx, id)
		if err != nil {
			return err
		}
		teams, err := s.q.LockOrganizationTeams(ctx, id)
		if err != nil {
			return err
		}
		for _, fn := range deleteChildren {
			if err := fn(ctx, tx, actor, id); err != nil {
				return err
			}
		}
		if err := affected(s.q.DeleteOrganization(ctx, id)); err != nil {
			return err
		}
		for _, row := range teams {
			t := Team(row)
			if err := recordTeam(ctx, tx, actor, audit.Delete, t, teamAudit.Values(t), id); err != nil {
				return err
			}
		}
		return recordOrganization(ctx, tx, actor, audit.Delete, o, organizationAudit.Values(o))
	})
}
