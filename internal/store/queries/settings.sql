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
