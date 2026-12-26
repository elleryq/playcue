package secret

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// MissingKeysError 表示資料庫中登記的金鑰不在設定中。
type MissingKeysError struct {
	IDs []string
}

func (e *MissingKeysError) Error() string {
	return fmt.Sprintf("encryption keys in use by the database are not configured (key id %s); "+
		"all replicas must use the same keys, and an old key must be kept until `playcue secret reencrypt` has finished",
		strings.Join(e.IDs, ", "))
}

// RegisterKeys 確認資料庫登記的金鑰都在 k 中，再登記用來加密的金鑰。缺少時回傳 *MissingKeysError，不登記。
//
// 使用 k 加密之前必須先呼叫，才能發現副本之間的金鑰不同。
func RegisterKeys(ctx context.Context, conn store.Conn, k *Keyring) error {
	if k == nil {
		return ErrNoKey
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.LockEncryptionKeys(ctx); err != nil {
			return fmt.Errorf("lock encryption keys: %w", err)
		}
		ids, err := q.ListEncryptionKeys(ctx)
		if err != nil {
			return fmt.Errorf("list encryption keys: %w", err)
		}
		var missing []string
		for _, id := range ids {
			if _, ok := k.keys[id]; !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			return &MissingKeysError{IDs: missing}
		}
		if err := q.AddEncryptionKey(ctx, k.active); err != nil {
			return fmt.Errorf("register encryption key: %w", err)
		}
		return nil
	})
}

// ForgetOldKeys 刪除其他金鑰的登記，回傳它們的識別。只能在所有密文都已重新加密之後呼叫。
func ForgetOldKeys(ctx context.Context, conn store.Conn, k *Keyring) ([]string, error) {
	if k == nil {
		return nil, ErrNoKey
	}
	ids, err := db.New(conn).DeleteOtherEncryptionKeys(ctx, k.active)
	if err != nil {
		return nil, fmt.Errorf("delete old encryption keys: %w", err)
	}
	return ids, nil
}
