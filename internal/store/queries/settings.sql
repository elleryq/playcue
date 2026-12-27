-- name: ListSettings :many
SELECT key, value, modified FROM settings ORDER BY key;

-- name: GetSetting :one
SELECT key, value, modified FROM settings WHERE key = $1;

-- name: UpsertSetting :exec
INSERT INTO settings (key, value, modified)
VALUES ($1, $2, now())
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, modified = EXCLUDED.modified;

-- name: DeleteSetting :exec
DELETE FROM settings WHERE key = $1;

-- name: GetSettings :many
-- 一次讀取多個設定（沒有修改過的設定不在結果中）。
SELECT key, value, modified FROM settings WHERE key = ANY(@keys::text[]);

-- name: LockSettings :many
SELECT key, value, modified FROM settings ORDER BY key FOR UPDATE;

-- name: ReplaceSettingCiphertext :exec
-- 重新加密，內容沒有改變，所以不更新 modified。
UPDATE settings SET value = @value WHERE key = @key;

-- name: LockSettingWrites :exec
-- 讓修改設定的交易依序執行，直到交易結束。沒有修改過的設定沒有資料列可以鎖。
SELECT pg_advisory_xact_lock(hashtextextended('playcue:settings', 0));

-- name: LockSettingsByKey :many
SELECT key, value, modified FROM settings WHERE key = ANY(@keys::text[]) ORDER BY key FOR UPDATE;
