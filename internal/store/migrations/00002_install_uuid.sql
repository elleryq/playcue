-- 每個安裝的唯一識別碼，對應 AWX 的 INSTALL_UUID 設定（唯讀），由 /api/v2/ping/ 回報。

-- +goose Up
INSERT INTO settings (key, value)
VALUES ('INSTALL_UUID', to_jsonb(gen_random_uuid()::text))
ON CONFLICT (key) DO NOTHING;

-- +goose Down
DELETE FROM settings WHERE key = 'INSTALL_UUID';
