-- 登入 session（internal/auth）。key_hash 是 cookie 中 token 的 SHA-256。

-- name: CreateSession :one
INSERT INTO sessions (key_hash, user_id, expires)
VALUES (@key_hash, @user_id, now() + make_interval(secs => @age_seconds::bigint))
RETURNING expires;

-- name: GetSession :one
-- 只回傳還沒有過期的 session。
SELECT user_id, expires FROM sessions WHERE key_hash = @key_hash AND expires > now();

-- name: TouchSession :one
-- 延長閒置逾時；已經過期的 session 不延長。
UPDATE sessions SET expires = now() + make_interval(secs => @age_seconds::bigint)
WHERE key_hash = @key_hash AND expires > now()
RETURNING expires;

-- name: DeleteSession :execrows
DELETE FROM sessions WHERE key_hash = @key_hash;

-- name: DeleteUserSessions :execrows
DELETE FROM sessions WHERE user_id = @user_id;

-- name: DeleteExpiredSessions :execrows
DELETE FROM sessions WHERE expires <= now();
