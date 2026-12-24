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
-- 刪除一批過期的 session（由舊到新）；略過其他交易鎖住的（例如正在登出），留到下一輪。
DELETE FROM sessions WHERE key_hash IN (
    SELECT s.key_hash FROM sessions s WHERE s.expires <= now()
    ORDER BY s.expires LIMIT @batch FOR UPDATE SKIP LOCKED
);

-- name: DeleteSessionsOverLimit :execrows
-- 保留使用者最新的 keep 個沒有過期的 session，刪除其他沒有過期的 session（SESSIONS_PER_USER，同 AWX：
-- 依建立時間由新到舊，過期的 session 不計算，由清理刪除）。current（剛建立的 session）一律當作最新的：
-- created 是交易開始的時間，先開始、後 commit 的交易可能比別人的 session 舊。
DELETE FROM sessions
WHERE key_hash IN (
    SELECT s.key_hash FROM sessions s
    WHERE s.user_id = @user_id AND s.expires > now()
    ORDER BY (s.key_hash = @current) DESC, s.created DESC, s.key_hash
    OFFSET @keep::bigint
);

-- name: LockUserForLogin :one
-- 登入時鎖住使用者（有 session 數上限時）：FOR NO KEY UPDATE 讓同一個使用者的登入依序執行，刪除超過上限的
-- session 時看得到之前的登入建立的 session；不與外鍵檢查的 FOR KEY SHARE 衝突。
SELECT id FROM users WHERE id = @id FOR NO KEY UPDATE;
