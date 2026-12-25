-- 驗證失敗的計數（ADR 0041）：key 是帳號與來源位址的 SHA-256，不存帳號原文。

-- +goose Up
CREATE TABLE auth_failures (
    key_hash     bytea PRIMARY KEY,
    failures     integer NOT NULL,
    last_failure timestamptz NOT NULL,
    locked_until timestamptz
);
CREATE INDEX auth_failures_last_failure_idx ON auth_failures (last_failure);

-- +goose Down
DROP TABLE auth_failures;
