-- 用來加密過機密欄位的金鑰（ADR 0043）。只有金鑰的識別，不是金鑰本身。

-- +goose Up
CREATE TABLE encryption_keys (
    key_id  text PRIMARY KEY,
    created timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE encryption_keys;
