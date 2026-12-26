-- 加密金鑰的登記（internal/secret、ADR 0043）。

-- name: LockEncryptionKeys :exec
-- 同時啟動的副本依序檢查與登記，不會各自登記不同的金鑰。不擋住讀取。
LOCK TABLE encryption_keys IN SHARE ROW EXCLUSIVE MODE;

-- name: ListEncryptionKeys :many
SELECT key_id FROM encryption_keys ORDER BY key_id;

-- name: AddEncryptionKey :exec
INSERT INTO encryption_keys (key_id) VALUES (@key_id) ON CONFLICT DO NOTHING;

-- name: LockEncryptionKey :execrows
-- 使用金鑰加密的交易鎖住登記，擋住 DeleteOtherEncryptionKeys 直到交易結束。0 列表示已經沒有登記。
SELECT 1 FROM encryption_keys WHERE key_id = @key_id FOR KEY SHARE;

-- name: DeleteOtherEncryptionKeys :many
DELETE FROM encryption_keys WHERE key_id <> @key_id RETURNING key_id;
