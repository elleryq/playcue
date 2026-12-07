package identity

import (
	"context"
	"time"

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
	row, err := s.q.CreateTeam(ctx, db.CreateTeamParams{
		Name: t.Name, Description: t.Description, OrganizationID: t.OrganizationID, ActorID: actor,
	})
	if err != nil {
		return Team{}, constraintError(err, teamConstraints(&t))
	}
	return Team(row), nil
}

// UpdateTeam 以 t 的內容更新 id 為 t.ID 的團隊。不存在時回傳 core.ErrNotFound。
func (s *Service) UpdateTeam(ctx context.Context, actor *int64, t Team) (Team, error) {
	if err := validateTeam(&t); err != nil {
		return Team{}, err
	}
	row, err := s.q.UpdateTeam(ctx, db.UpdateTeamParams{
		ID: t.ID, Name: t.Name, Description: t.Description, OrganizationID: t.OrganizationID, ActorID: actor,
	})
	if err != nil {
		return Team{}, constraintError(notFound(err), teamConstraints(&t))
	}
	return Team(row), nil
}

// DeleteTeam 刪除團隊。不存在時回傳 core.ErrNotFound。
func (s *Service) DeleteTeam(ctx context.Context, id int64) error {
	return affected(s.q.DeleteTeam(ctx, id))
}
