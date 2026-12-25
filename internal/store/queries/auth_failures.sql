-- name: AuthFailureState :one
-- 回傳 key 目前的失敗次數（最後一次失敗或鎖定結束超過 window_seconds 秒時為 0，同 RecordAuthFailure）與還要
-- 鎖定的秒數（無條件進位；沒有鎖定時為 0）。沒有計數時沒有資料列。
SELECT
    CASE WHEN GREATEST(last_failure, COALESCE(locked_until, last_failure)) < now() - make_interval(0, 0, 0, 0, 0, 0, sqlc.arg(window_seconds)::bigint)
        THEN 0 ELSE failures END::integer AS failures,
    GREATEST(0, ceil(extract(epoch FROM locked_until - now())))::bigint AS wait
FROM auth_failures WHERE key_hash = @key_hash;

-- name: RecordAuthFailure :one
-- 記錄一次失敗並回傳目前的次數。最後一次失敗或鎖定結束超過 window_seconds 秒時重新計算。
INSERT INTO auth_failures (key_hash, failures, last_failure)
VALUES (@key_hash, 1, now())
ON CONFLICT (key_hash) DO UPDATE SET
    failures = CASE
        WHEN GREATEST(auth_failures.last_failure, COALESCE(auth_failures.locked_until, auth_failures.last_failure)) < now() - make_interval(0, 0, 0, 0, 0, 0, sqlc.arg(window_seconds)::bigint)
        THEN 1 ELSE auth_failures.failures + 1 END,
    last_failure = now()
RETURNING failures;

-- name: LockAuthFailures :exec
-- 從現在起鎖定 seconds 秒。
UPDATE auth_failures SET locked_until = now() + make_interval(0, 0, 0, 0, 0, 0, sqlc.arg(seconds)::bigint)
WHERE key_hash = @key_hash;

-- name: ResetAuthFailures :exec
DELETE FROM auth_failures WHERE key_hash = @key_hash;

-- name: DeleteExpiredAuthFailures :execrows
-- 刪除一批最後一次失敗與鎖定都已超過 window_seconds 秒的計數；略過其他交易鎖住的，留到下一輪。
DELETE FROM auth_failures WHERE key_hash IN (
    SELECT key_hash FROM auth_failures
    WHERE last_failure < now() - make_interval(0, 0, 0, 0, 0, 0, sqlc.arg(window_seconds)::bigint)
      AND (locked_until IS NULL OR locked_until < now() - make_interval(0, 0, 0, 0, 0, 0, sqlc.arg(window_seconds)::bigint))
    LIMIT @batch::integer
    FOR UPDATE SKIP LOCKED
);

