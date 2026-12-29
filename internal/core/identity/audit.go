package identity

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/store/db"
)

// fieldPassword 是密碼在稽核紀錄中的欄位名稱。只記錄有修改，不含雜湊。
const fieldPassword = "password"

// 稽核紀錄的欄位（ADR 0033）。新增資料表的欄位時要在這裡宣告，否則修改不會被記錄。last_login 不記錄。
var (
	userAudit = audit.Define(audit.TypeUser, []audit.Field[User]{
		{Name: "username", Get: func(u User) any { return u.Username }},
		{Name: "email", Get: func(u User) any { return u.Email }},
		{Name: "first_name", Get: func(u User) any { return u.FirstName }},
		{Name: "last_name", Get: func(u User) any { return u.LastName }},
		{Name: "is_superuser", Get: func(u User) any { return u.IsSuperuser }},
	}, fieldPassword)
	organizationAudit = audit.Define(audit.TypeOrganization, []audit.Field[Organization]{
		{Name: "name", Get: func(o Organization) any { return o.Name }},
		{Name: "description", Get: func(o Organization) any { return o.Description }},
		{Name: "max_hosts", Get: func(o Organization) any { return o.MaxHosts }},
		{Name: "default_environment", Get: func(o Organization) any { return o.DefaultEnvironmentID }},
	})
	teamAudit = audit.Define(audit.TypeTeam, []audit.Field[Team]{
		{Name: "name", Get: func(t Team) any { return t.Name }},
		{Name: "description", Get: func(t Team) any { return t.Description }},
		{Name: "organization", Get: func(t Team) any { return t.OrganizationID }},
	})
)

// inTx 在交易中執行 fn；s 已經在交易中時使用 savepoint。變更與它的稽核紀錄要在同一個 fn 中。
func (s *Service) inTx(ctx context.Context, fn func(tx pgx.Tx, s *Service) error) error {
	return pgx.BeginFunc(ctx, s.conn, func(tx pgx.Tx) error { return fn(tx, s.WithTx(tx)) })
}

// recordUser 記錄使用者的變更。組織是他所屬的組織與 also（即將加入的），刪除時要在刪除之前呼叫。
func recordUser(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, u User, changes audit.Changes, also ...int64) error {
	orgs, err := db.New(tx).ListUserOrganizationIDs(ctx, u.ID)
	if err != nil {
		return err
	}
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeUser, ID: u.ID, Name: u.Username},
		Organizations: append(orgs, also...), Subject: u.ID, Changes: changes,
	})
}

func recordOrganization(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, o Organization, changes audit.Changes) error {
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeOrganization, ID: o.ID, Name: o.Name},
		Organizations: []int64{o.ID}, Changes: changes,
	})
}

// recordTeam 記錄團隊的變更。orgs 是團隊所屬的組織；移到其他組織時是新舊兩個。
func recordTeam(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, t Team, changes audit.Changes, orgs ...int64) error {
	return audit.Record(ctx, tx, actor, audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeTeam, ID: t.ID, Name: t.Name},
		Organizations: slices.Compact(orgs), Changes: changes,
	})
}
