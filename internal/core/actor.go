package core

import "errors"

// ErrUnknownActor 表示寫入方法的 actor 不是存在的使用者，例如操作期間 actor 被刪除。
// 這不是請求內容的錯誤，API 層應視為驗證失效處理，而不是 400。
var ErrUnknownActor = errors.New("actor is not an existing user")

// actorConstraints 是 created_by_id／modified_by_id 指向 users 的外鍵名稱。
// 名稱由 PostgreSQL 產生，不以字尾判斷，避免名稱被截短或名稱相似的其他外鍵造成誤判；
// TestActorConstraints 從資料庫核對這份清單，新增有這兩個欄位的資料表時要更新。
var actorConstraints = map[string]bool{
	"users_created_by_id_fkey":                   true,
	"users_modified_by_id_fkey":                  true,
	"organizations_created_by_id_fkey":           true,
	"organizations_modified_by_id_fkey":          true,
	"teams_created_by_id_fkey":                   true,
	"teams_modified_by_id_fkey":                  true,
	"role_definitions_created_by_id_fkey":        true,
	"role_definitions_modified_by_id_fkey":       true,
	"role_user_assignments_created_by_id_fkey":   true,
	"role_team_assignments_created_by_id_fkey":   true,
	"credentials_created_by_id_fkey":             true,
	"unified_jobs_created_by_id_fkey":            true,
	"unified_jobs_modified_by_id_fkey":           true,
	"credentials_modified_by_id_fkey":            true,
	"inventories_created_by_id_fkey":             true,
	"inventories_modified_by_id_fkey":            true,
	"hosts_created_by_id_fkey":                   true,
	"hosts_modified_by_id_fkey":                  true,
	"groups_created_by_id_fkey":                  true,
	"groups_modified_by_id_fkey":                 true,
	"execution_environments_created_by_id_fkey":  true,
	"execution_environments_modified_by_id_fkey": true,
	"projects_created_by_id_fkey":                true,
	"projects_modified_by_id_fkey":               true,
	"job_templates_created_by_id_fkey":           true,
	"job_templates_modified_by_id_fkey":          true,
	"tokens_created_by_id_fkey":                  true,
	"tokens_modified_by_id_fkey":                 true,
}

// IsActorConstraint 回傳 constraint 是否為 created_by_id／modified_by_id 指向 users 的外鍵。
// 違反這些外鍵時，寫入方法回傳 ErrUnknownActor。
func IsActorConstraint(name string) bool { return actorConstraints[name] }

// ActorConstraints 回傳所有 created_by_id／modified_by_id 的外鍵名稱（給測試核對）。
func ActorConstraints() []string {
	names := make([]string, 0, len(actorConstraints))
	for name := range actorConstraints {
		names = append(names, name)
	}
	return names
}
