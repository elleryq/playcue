-- 密碼的版本：每次修改密碼加 1（重新雜湊同一個密碼不算）。Basic 驗證時記下，寫入前在交易中比對，
-- 擋住驗證之後、處理之前密碼被重設的請求（ADR 0032）。

-- +goose Up
ALTER TABLE users ADD COLUMN password_version bigint NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE users DROP COLUMN password_version;
