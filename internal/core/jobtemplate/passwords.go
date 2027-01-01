package jobtemplate

import (
	"context"

	"github.com/elleryq/playcue/internal/core/job"
)

// CredentialPrompts 回傳還沒結束的 job 啟動時輸入的密碼，依 credential 分組（credential 的 id → 欄位 → 值），給
// credential.Service.Resolve 使用。含有明文，不可記錄。
func (s *Service) CredentialPrompts(ctx context.Context, j Job) (map[int64]map[string]string, error) {
	out := map[int64]map[string]string{}
	passwords, err := job.Passwords(ctx, s.conn, s.keys, j.ID)
	if err != nil || len(passwords) == 0 {
		return out, err
	}
	creds, err := loadCredentials(ctx, s.creds, j.Credentials)
	if err != nil {
		return nil, err
	}
	for id, c := range creds {
		values, err := c.PromptValues(c.typ, passwords)
		if err != nil {
			return nil, err
		}
		if len(values) > 0 {
			out[id] = values
		}
	}
	return out, nil
}
