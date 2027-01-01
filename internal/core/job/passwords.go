package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

func passwordRef(id int64) secret.Ref {
	return secret.Ref{Type: "job", ID: strconv.FormatInt(id, 10), Field: "passwords"}
}

// SavePasswords 在建立工作的交易中，加密並存放啟動時輸入的密碼（名稱 → 值，ADR 0053）。工作結束時由資料庫的 trigger
// 刪除。
func SavePasswords(ctx context.Context, tx pgx.Tx, keys *secret.Keyring, id int64, passwords map[string]string) error {
	if len(passwords) == 0 {
		return nil
	}
	plaintext, err := json.Marshal(passwords)
	if err != nil {
		return errors.New("encode job passwords") // err 可能含有內容
	}
	data, err := keys.Encrypt(ctx, tx, passwordRef(id), plaintext)
	if err != nil {
		return err
	}
	return db.New(tx).SaveJobPasswords(ctx, db.SaveJobPasswordsParams{JobID: id, Data: data})
}

// Passwords 回傳還沒結束的工作啟動時輸入的密碼，沒有時是空的。內容是明文，不可記錄。
func Passwords(ctx context.Context, conn store.Conn, keys *secret.Keyring, id int64) (map[string]string, error) {
	data, err := db.New(conn).GetJobPasswords(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	plaintext, err := keys.Decrypt(passwordRef(id), data)
	if err != nil {
		return nil, fmt.Errorf("job %d: passwords: %w", id, err)
	}
	var out map[string]string
	if json.Unmarshal(plaintext, &out) != nil { // 錯誤可能含有內容
		return nil, fmt.Errorf("job %d: invalid passwords", id)
	}
	return out, nil
}

// ReencryptPasswords 在更換金鑰的交易中重新加密還沒結束的工作的密碼，回傳修改的數量（ADR 0043）。
func ReencryptPasswords(ctx context.Context, tx pgx.Tx, keys *secret.Keyring) (int, error) {
	q := db.New(tx)
	rows, err := q.LockJobPasswords(ctx)
	if err != nil {
		return 0, fmt.Errorf("list job passwords: %w", err)
	}
	n := 0
	var errs []error
	for _, row := range rows {
		data, changed, err := keys.Reencrypt(passwordRef(row.JobID), row.Data)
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
