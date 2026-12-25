-- 共用的 advisory lock。

-- name: TryAdvisoryLock :one
-- 取得 session 層級的 advisory lock，已被其他連線持有時回傳 false，不等待；連線結束時放開。
-- 只能在專用連線上使用（見 bus.Leader、ADR 0042），不可用連線池。
SELECT pg_try_advisory_lock(@key::bigint);
