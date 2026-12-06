-- 執行期設定（見 internal/settings）。只存被修改過的設定，沒有資料列表示使用預設值。

-- +goose Up
CREATE TABLE settings (
    key      text PRIMARY KEY,
    value    jsonb NOT NULL,
    modified timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE settings;
