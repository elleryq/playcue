-- 執行中的 worker 行程（ADR 0042）。一筆是一個行程，不是一個節點名稱：重新啟動時新增一筆，
-- 前一個行程的紀錄留到判定失聯時處理，所以 name 可以重複。

-- +goose Up
CREATE TABLE workers (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name           text NOT NULL,
    started        timestamptz NOT NULL DEFAULT now(),
    last_heartbeat timestamptz NOT NULL DEFAULT now()
);

-- 負責者判定失聯之前寫入這一列，確認資料庫可以寫入並取得它的時間。最多一列。
CREATE TABLE worker_checks (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    checked   timestamptz NOT NULL
);

-- +goose Down
DROP TABLE worker_checks;
DROP TABLE workers;
