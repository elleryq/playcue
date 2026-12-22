-- 登入 session（internal/auth）。key_hash 是 cookie 中 token 的 SHA-256。

-- name: CreateSession :one
INSERT INTO sessions (key_hash, user_id, expires)
VALUES (@key_hash, @user_id, now() + make_interval(secs => @age_seconds::bigint))
RETURNING expires;

-- name: GetSession :one
-- 只回傳還沒有過期的 session。以資料庫的時間判斷，與 expires 的基準相同：
-- remaining_seconds 是剩餘秒數；idle 表示剩餘時間少於 refresh_below 秒（要延長），
-- over_age 表示超過閒置逾時（逾時被調短，要縮短）。
SELECT user_id, expires,
    EXTRACT(EPOCH FROM expires - now())::float8 AS remaining_seconds,
    (expires < now() + make_interval(secs => @refresh_below_seconds::bigint))::boolean AS idle,
    (expires > now() + make_interval(secs => @age_seconds::bigint))::boolean AS over_age
FROM sessions WHERE key_hash = @key_hash AND expires > now();

-- name: TouchSession :one
-- 延長閒置逾時；已經過期的 session 不延長。
UPDATE sessions SET expires = now() + make_interval(secs => @age_seconds::bigint)
WHERE key_hash = @key_hash AND expires > now()
RETURNING expires;

-- name: ShortenSession :one
-- 把到期時間縮短到不超過閒置逾時（逾時被調短時），不會延長；已經過期的 session 不處理。
UPDATE sessions SET expires = LEAST(expires, now() + make_interval(secs => @age_seconds::bigint))
WHERE key_hash = @key_hash AND expires > now()
RETURNING expires, EXTRACT(EPOCH FROM expires - now())::float8 AS remaining_seconds;

-- name: LockSession :one
-- 在交易中鎖住還沒有過期的 session 直到交易結束：擋住登出與刪除，但不擋延長（見 auth.Recheck）。
SELECT 1 FROM sessions WHERE key_hash = @key_hash AND expires > now() FOR KEY SHARE;

-- name: DeleteSession :one
-- valid 表示刪除時還沒有過期：過期的 session 已經不能使用，刪除它不算登出。
DELETE FROM sessions WHERE key_hash = @key_hash
RETURNING user_id, (expires > now())::boolean AS valid;

-- name: DeleteUserSessions :execrows
DELETE FROM sessions WHERE user_id = @user_id;

-- name: DeleteOtherUserSessions :execrows
-- 刪除使用者除了 key_hash 以外的 session（修改自己的密碼時保留目前的 session）。
DELETE FROM sessions WHERE user_id = @user_id AND key_hash <> @key_hash;

-- name: DeleteExpiredSessions :execrows
DELETE FROM sessions WHERE expires <= now();
