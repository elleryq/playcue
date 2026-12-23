-- 共用的 advisory lock。

-- name: TryAdvisoryXactLock :one
-- 取得 advisory lock，已被其他交易持有時回傳 false，不等待；鎖在交易結束時放開。
-- 給定期清理使用，讓同一時間只有一個副本執行（key 各自不同，見各套件的常數）。
SELECT pg_try_advisory_xact_lock(@key::bigint);
