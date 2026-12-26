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
// 行程啟動時呼叫一次，才能發現副本之間的金鑰不同；沒有登記的金鑰不能加密。
func RegisterKeys(ctx context.Context, conn store.Conn, k *Keyring) error {
	if k == nil {
		return ErrNoKey
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return register(ctx, db.New(tx), k) })
}

// register 鎖住登記的資料表直到交易結束，檢查並登記 k 的金鑰。
func register(ctx context.Context, q *db.Queries, k *Keyring) error {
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
}

// Rotate 移除其他金鑰的登記，並以 reencrypt 重新加密所有密文，回傳移除的金鑰識別。全部在一個交易中，
// 失敗時都不改變。
//
// 先移除登記：等待以舊金鑰加密的交易結束，之後的都會失敗（ErrKeyRetired），所以 reencrypt 不會漏掉。
func Rotate(ctx context.Context, conn store.Conn, k *Keyring, reencrypt func(ctx context.Context, tx pgx.Tx) error) (removed []string, err error) {
	if k == nil {
		return nil, ErrNoKey
	}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := register(ctx, q, k); err != nil {
			return err
		}
		if removed, err = q.DeleteOtherEncryptionKeys(ctx, k.active); err != nil {
			return fmt.Errorf("delete old encryption keys: %w", err)
		}
		return reencrypt(ctx, tx)
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}
