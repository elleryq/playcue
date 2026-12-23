-- personal access token（internal/auth）。token_hash 是 token 的 SHA-256。

-- name: CreateToken :one
INSERT INTO tokens (token_hash, user_id, description, scope, expires, created_by_id, modified_by_id)
VALUES (@token_hash, @user_id, @description, @scope, now() + make_interval(secs => @age_seconds::bigint), @actor_id, @actor_id)
RETURNING id, user_id, application_id, description, scope, expires, last_used, created, modified, created_by_id, modified_by_id;

-- name: GetValidToken :one
-- 只回傳還沒有過期的 token。stale 表示 last_used 要更新：沒有用過，或上次記錄在 stale_seconds 秒之前。
SELECT id, user_id, scope,
    (last_used IS NULL OR last_used < now() - make_interval(secs => @stale_seconds::bigint))::boolean AS stale
FROM tokens WHERE token_hash = @token_hash AND expires > now();

-- name: TouchToken :exec
-- 同時有多個請求時只有一個會寫入：等到鎖之後條件已經不成立。
UPDATE tokens SET last_used = now()
WHERE id = @id AND (last_used IS NULL OR last_used < now() - make_interval(secs => @stale_seconds::bigint));

-- name: LockTokenForUpdate :one
-- 修改之前鎖住 token 並讀出原本的內容，給稽核紀錄比對。
SELECT id, user_id, application_id, description, scope, expires, last_used, created, modified, created_by_id, modified_by_id
FROM tokens WHERE id = @id FOR UPDATE;

-- name: UpdateToken :one
-- 參數為 NULL 的欄位不修改，同時修改不同欄位時不會蓋掉對方的結果。
UPDATE tokens SET
    description = COALESCE(sqlc.narg(description), description),
    scope = COALESCE(sqlc.narg(scope), scope),
    modified = now(), modified_by_id = sqlc.narg(actor_id)
WHERE id = @id
RETURNING id, user_id, application_id, description, scope, expires, last_used, created, modified, created_by_id, modified_by_id;

-- name: DeleteToken :one
DELETE FROM tokens WHERE id = @id
RETURNING id, user_id, application_id, description, scope, expires, last_used, created, modified, created_by_id, modified_by_id;

-- name: DeleteUserTokens :many
DELETE FROM tokens WHERE user_id = @user_id
RETURNING id, user_id, application_id, description, scope, expires, last_used, created, modified, created_by_id, modified_by_id;

-- name: LockTokenUser :one
-- 建立、修改 token 之前先鎖住使用者，鎖的順序才會是使用者、token（見 Tokens.Create、Tokens.Update）。
-- FOR SHARE 也擋住修改密碼，Basic 的 password_version 在交易結束前不會改變。
SELECT id FROM users WHERE id = @id FOR SHARE;

-- name: LockToken :one
-- 在交易中鎖住還沒有過期的 token 直到交易結束：擋住撤銷與修改 scope（見 auth.Recheck）。
SELECT scope FROM tokens WHERE id = @id AND expires > now() FOR SHARE;

-- name: DeleteExpiredTokens :execrows
-- 刪除一批過期的 token（由舊到新）。略過其他交易鎖住的 token，不與同時刪除同一個使用者多個 token
-- 的交易互相等待；留到下一輪。
DELETE FROM tokens WHERE id IN (
    SELECT t.id FROM tokens t WHERE t.expires <= now()
    ORDER BY t.expires LIMIT @batch FOR UPDATE SKIP LOCKED
);
