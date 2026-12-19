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

// Team 是一個團隊，屬於一個組織，name 在組織內唯一。
type Team struct {
	ID             int64     `db:"id"`
	Name           string    `db:"name"`
	Description    string    `db:"description"`
	OrganizationID int64     `db:"organization_id"`
	Created        time.Time `db:"created"`
	Modified       time.Time `db:"modified"`
	CreatedByID    *int64    `db:"created_by_id"`
	ModifiedByID   *int64    `db:"modified_by_id"`
}

const teamColumns = "{t}.id, {t}.name, {t}.description, {t}.organization_id, " +
	"{t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id"

// teamConstraints 的訊息同 Django 的 unique_together 與 DRF 的 PrimaryKeyRelatedField。
func teamConstraints(t *Team) constraintErrors {
	return constraintErrors{
		"teams_organization_id_name_key": func() *core.ValidationError {
			ve := &core.ValidationError{}
			ve.AddNonField("Team with this Organization and Name already exists.")
			return ve
		},
		"teams_organization_id_fkey": func() *core.ValidationError {
			return core.FieldError("organization", invalidPK(t.OrganizationID))
		},
	}
}

// ListTeams 回傳符合查詢（以 TeamSchema 組成）的一頁團隊。
func (s *Service) ListTeams(ctx context.Context, q *query.Query, limit, offset int) ([]Team, error) {
	return list[Team](ctx, s.conn, TeamSchema, q, teamColumns, limit, offset)
}

// CountTeams 回傳符合查詢的團隊數。
func (s *Service) CountTeams(ctx context.Context, q *query.Query) (int64, error) {
	return count(ctx, s.conn, TeamSchema, q)
}

// GetTeam 以 id 查詢團隊；不存在時回傳 core.ErrNotFound。
func (s *Service) GetTeam(ctx context.Context, id int64) (Team, error) {
	return get[Team](ctx, s.conn, TeamSchema, teamColumns, id)
}

// CreateTeam 建立團隊。t 的 ID 與時間欄位會被忽略；組織不存在時回傳驗證錯誤。
func (s *Service) CreateTeam(ctx context.Context, actor *int64, t Team) (Team, error) {
	if err := validateTeam(&t); err != nil {
		return Team{}, err
	}
	var out Team
	err := s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		row, err := s.q.CreateTeam(ctx, db.CreateTeamParams{
			Name: t.Name, Description: t.Description, OrganizationID: t.OrganizationID, ActorID: actor,
		})
		if err != nil {
			return constraintError(err, teamConstraints(&t))
		}
		out = Team(row)
		return recordTeam(ctx, tx, actor, audit.Create, out, teamAudit.Values(out), out.OrganizationID)
	})
	return out, err
}

// LockTeam 在交易中（以 WithTx 取得的 Service）鎖住團隊並回傳最新的內容，直到交易結束；不存在時回傳
// core.ErrNotFound。要同時鎖住使用者時，先鎖團隊（ADR 0031）。
//
// orgID 是之後要寫入的組織（nil 表示不修改），先於團隊以 FOR KEY SHARE 鎖住，與刪除組織（先鎖組織，再
// cascade 刪除團隊）的順序相同。組織不存在時回傳 organization 的欄位錯誤。
func (s *Service) LockTeam(ctx context.Context, id int64, orgID *int64) (Team, error) {
	var orgErr error
	if orgID != nil {
		_, err := s.q.KeyShareOrganization(ctx, *orgID)
		switch err = notFound(err); {
		case errors.Is(err, core.ErrNotFound):
			orgErr = core.FieldError("organization", invalidPK(*orgID))
		case err != nil:
			return Team{}, err
		}
	}
	row, err := s.q.LockTeam(ctx, id)
	if err != nil {
		return Team{}, notFound(err)
	}
	// 鎖住團隊的錯誤優先於組織不存在，所以到這裡才回傳 orgErr：團隊可能隨著組織一起被刪除，這時要回報
	// 團隊不存在，而不是欄位錯誤。
	if orgErr != nil {
		return Team{}, orgErr
	}
	return Team(row), nil
}

// UpdateTeam 以 t 的內容更新 id 為 t.ID 的團隊。不存在時回傳 core.ErrNotFound。
func (s *Service) UpdateTeam(ctx context.Context, actor *int64, t Team) (Team, error) {
	if err := validateTeam(&t); err != nil {
		return Team{}, err
	}
	var out Team
	err := s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		// 不在這裡鎖新的組織：呼叫端可能已經鎖住團隊，這時再鎖組織會與刪除組織的順序相反。
		cur, err := s.LockTeam(ctx, t.ID, nil)
		if err != nil {
			return err
		}
		row, err := s.q.UpdateTeam(ctx, db.UpdateTeamParams{
			ID: t.ID, Name: t.Name, Description: t.Description, OrganizationID: t.OrganizationID, ActorID: actor,
		})
		if err != nil {
			return constraintError(notFound(err), teamConstraints(&t))
		}
		out = Team(row)
		changes := teamAudit.Diff(cur, out)
		if len(changes) == 0 {
			return nil
		}
		return recordTeam(ctx, tx, actor, audit.Update, out, changes, cur.OrganizationID, out.OrganizationID)
	})
	return out, err
}

// DeleteTeam 刪除團隊。不存在時回傳 core.ErrNotFound。
func (s *Service) DeleteTeam(ctx context.Context, actor *int64, id int64) error {
	return s.inTx(ctx, func(tx pgx.Tx, s *Service) error {
		row, err := s.q.DeleteTeam(ctx, id)
		if err != nil {
			return notFound(err)
		}
		t := Team(row)
		return recordTeam(ctx, tx, actor, audit.Delete, t, teamAudit.Values(t), t.OrganizationID)
	})
}
