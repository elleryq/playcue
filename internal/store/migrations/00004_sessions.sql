-- 登入 session（見 internal/auth 與 ADR 0024）。
-- cookie 是隨機 token，這裡只存它的 SHA-256，資料庫外洩時無法直接拿來登入。

-- +goose Up
CREATE TABLE sessions (
    key_hash bytea PRIMARY KEY,
    user_id  bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    created  timestamptz NOT NULL DEFAULT now(),
    expires  timestamptz NOT NULL
);
CREATE INDEX sessions_user_id_idx ON sessions (user_id);
CREATE INDEX sessions_expires_idx ON sessions (expires);

-- +goose Down
DROP TABLE sessions;
