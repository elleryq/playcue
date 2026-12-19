package identity

import (
	"context"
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
	MaxHosts     int32     `db:"max_hosts"`
	Created      time.Time `db:"created"`
	Modified     time.Time `db:"modified"`
	CreatedByID  *int64    `db:"created_by_id"`
	ModifiedByID *int64    `db:"modified_by_id"`
}

const organizationColumns = "{t}.id, {t}.name, {t}.description, {t}.max_hosts, " +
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
		row, err := s.q.CreateOrganization(ctx, db.CreateOrganizationParams{
			Name: o.Name, Description: o.Description, MaxHosts: o.MaxHosts, ActorID: actor,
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

// UpdateOrganization 以 o 的內容更新 id 為 o.ID 的組織。不存在時回傳 core.ErrNotFound。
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
			ID: o.ID, Name: o.Name, Description: o.Description, MaxHosts: o.MaxHosts, ActorID: actor,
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

// DeleteOrganization 刪除組織，組織下的團隊一併刪除，各有一筆稽核紀錄。不存在時回傳 core.ErrNotFound。
//
// 先鎖組織、再依 id 的順序鎖它的團隊：鎖住組織後不會有團隊建立在或移到這個組織。
func (s *Service) DeleteOrganization(ctx context.Context, actor *int64, id int64) error {
	return s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		o, err := s.LockOrganization(ctx, id)
		if err != nil {
			return err
		}
		teams, err := s.q.LockOrganizationTeams(ctx, id)
		if err != nil {
			return err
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
