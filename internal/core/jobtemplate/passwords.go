package jobtemplate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/store/db"
)

func passwordRef(jobID int64) secret.Ref {
	return secret.Ref{Type: "job", ID: strconv.FormatInt(jobID, 10), Field: "passwords"}
}

// savePasswords 加密並存放啟動時輸入的密碼（名稱 → 值）。job 結束時由資料庫的 trigger 刪除。
func (s *Service) savePasswords(ctx context.Context, tx pgx.Tx, jobID int64, passwords map[string]string) error {
	if len(passwords) == 0 {
		return nil
	}
	plaintext, err := json.Marshal(passwords)
	if err != nil {
		return errors.New("encode job passwords") // err 可能含有內容
	}
	data, err := s.keys.Encrypt(ctx, tx, passwordRef(jobID), plaintext)
	if err != nil {
		return err
	}
	return db.New(tx).SaveJobPasswords(ctx, db.SaveJobPasswordsParams{JobID: jobID, Data: data})
}

// CredentialPrompts 回傳還沒結束的 job 啟動時輸入的密碼，依 credential 分組（credential 的 id → 欄位 → 值），給
// credential.Service.Resolve 使用。含有明文，不可記錄。
func (s *Service) CredentialPrompts(ctx context.Context, j Job) (map[int64]map[string]string, error) {
	out := map[int64]map[string]string{}
	data, err := db.New(s.conn).GetJobPasswords(ctx, j.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	plaintext, err := s.keys.Decrypt(passwordRef(j.ID), data)
	if err != nil {
		return nil, fmt.Errorf("job %d: passwords: %w", j.ID, err)
	}
	var passwords map[string]string
	if err := json.Unmarshal(plaintext, &passwords); err != nil {
		return nil, fmt.Errorf("job %d: invalid passwords", j.ID)
	}
	creds, err := loadCredentials(ctx, s.creds, j.Credentials)
	if err != nil {
		return nil, err
	}
	for id, c := range creds {
		names, err := c.Prompts(c.typ)
		if err != nil {
			return nil, err
		}
		for name, field := range names {
			if v, ok := passwords[name]; ok {
				if out[id] == nil {
					out[id] = map[string]string{}
				}
				out[id][field] = v
			}
		}
	}
	return out, nil
}

// Reencrypt 在更換金鑰的交易中重新加密還沒結束的 job 的密碼，回傳修改的數量（ADR 0043）。
func (s *Service) Reencrypt(ctx context.Context, tx pgx.Tx) (int, error) {
	q := db.New(tx)
	rows, err := q.LockJobPasswords(ctx)
	if err != nil {
		return 0, fmt.Errorf("list job passwords: %w", err)
	}
	n := 0
	var errs []error
	for _, row := range rows {
		data, changed, err := s.keys.Reencrypt(passwordRef(row.JobID), row.Data)
		if err != nil {
			errs = append(errs, fmt.Errorf("job %d: passwords: %w", row.JobID, err))
			continue
		}
		if !changed {
			continue
		}
		if err := q.UpdateJobPasswords(ctx, db.UpdateJobPasswordsParams{JobID: row.JobID, Data: data}); err != nil {
			return 0, fmt.Errorf("job %d: %w", row.JobID, err)
		}
		n++
	}
	return n, errors.Join(errs...)
}
