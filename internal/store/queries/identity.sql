-- 使用者、組織、團隊（internal/core/identity）。列表查詢以 internal/query 組成，不在這裡。
-- 回傳使用者的查詢不包含 password。

-- name: CreateUser :one
INSERT INTO users (username, email, first_name, last_name, password, is_superuser, created_by_id, modified_by_id)
VALUES (@username, @email, @first_name, @last_name, @password, @is_superuser, @actor_id, @actor_id)
RETURNING id, username, email, first_name, last_name, is_superuser, last_login, created, modified, created_by_id, modified_by_id;

-- name: UpdateUser :one
UPDATE users
SET username = @username, email = @email, first_name = @first_name, last_name = @last_name,
    is_superuser = @is_superuser, modified = now(), modified_by_id = @actor_id
WHERE id = @id
RETURNING id, username, email, first_name, last_name, is_superuser, last_login, created, modified, created_by_id, modified_by_id;

-- name: LockUsers :many
-- 在交易中依 id 的順序鎖住使用者，直到交易結束；也會擋住新增指向這些使用者的角色指派
-- （外鍵的 KEY SHARE）。固定順序避免兩個交易以相反的順序互相等待。
SELECT id FROM users WHERE id = ANY (@ids::bigint[]) ORDER BY id FOR UPDATE;

-- name: ShareLockUser :one
-- 在交易中以 FOR SHARE 鎖住使用者，直到交易結束：擋住對他的修改與刪除，但不擋其他交易以他為
-- created_by／modified_by（外鍵的 KEY SHARE 相容），給以 actor 身分建立物件前重新檢查權限使用。
SELECT id FROM users WHERE id = @id FOR SHARE;

-- name: SetUserPassword :execrows
UPDATE users SET password = @password, password_version = password_version + 1, modified = now(), modified_by_id = @actor_id
WHERE id = @id;

-- name: UserHasPassword :one
SELECT (password IS NOT NULL)::boolean FROM users WHERE id = @id;

-- name: RehashUserPassword :execrows
-- 只在密碼沒有被同時修改時寫回（ADR 0023），不更新 modified。
UPDATE users SET password = @new_password WHERE id = @id AND password = @old_password;

-- name: GetUserPassword :one
-- password_version 與雜湊在同一個查詢中讀出：驗證通過的密碼就是這個版本。
SELECT id, password, password_version FROM users WHERE username = @username;

-- name: GetUserPasswordVersion :one
SELECT password_version FROM users WHERE id = @id;

-- name: UpdateUserLastLogin :execrows
UPDATE users SET last_login = now() WHERE id = @id;

-- name: ListUserOrganizationIDs :many
-- 使用者所屬的組織：在組織上有含 member_organization 的指派。給稽核紀錄使用。
SELECT DISTINCT a.object_id::bigint AS id FROM role_user_assignments a
JOIN role_definition_permissions p ON p.role_definition_id = a.role_definition_id AND p.permission = 'member_organization'
WHERE a.user_id = @user_id AND a.content_type = 'organization'
ORDER BY 1;

-- name: DeleteUser :execrows
DELETE FROM users WHERE id = @id;

-- name: CreateOrganization :one
INSERT INTO organizations (name, description, max_hosts, default_environment_id, created_by_id, modified_by_id)
VALUES (@name, @description, @max_hosts, sqlc.narg(default_environment_id), @actor_id, @actor_id)
RETURNING id, name, description, max_hosts, default_environment_id, created, modified, created_by_id, modified_by_id;

-- name: LockOrganization :one
-- 在交易中鎖住組織並回傳最新的內容，直到交易結束。用 FOR UPDATE 而不是 FOR NO KEY UPDATE：之後修改
-- 名稱時不必升級鎖，避免與先以 KEY SHARE 鎖住組織、再鎖住使用者的角色指派互相等待（ADR 0031）。
SELECT id, name, description, max_hosts, default_environment_id, created, modified, created_by_id, modified_by_id
FROM organizations WHERE id = @id FOR UPDATE;

-- name: LockOrganizationsForDelete :many
-- 刪除組織之前，依 id 的順序一次鎖住它與受影響的組織：以它的 execution environment 為預設的，以及有
-- execution environment 使用它的 credential 的。刪除時會清除這些欄位；之後才鎖住會與修改那些組織的請求，
-- 或同時刪除它們的請求互相等待。
SELECT o.id FROM organizations o
WHERE o.id = @id
    OR o.default_environment_id IN (SELECT e.id FROM execution_environments e WHERE e.organization_id = @id)
    OR o.id IN (SELECT e.organization_id FROM execution_environments e JOIN credentials c ON c.id = e.credential_id
                WHERE c.organization_id = @id)
ORDER BY o.id FOR UPDATE;

-- name: KeyShareOrganization :one
-- 在交易中擋住組織被刪除，給把團隊移到組織前使用，見 identity.LockTeam。
SELECT id FROM organizations WHERE id = @id FOR KEY SHARE;

-- name: UpdateOrganization :one
UPDATE organizations
SET name = @name, description = @description, max_hosts = @max_hosts,
    default_environment_id = sqlc.narg(default_environment_id), modified = now(), modified_by_id = @actor_id
WHERE id = @id
RETURNING id, name, description, max_hosts, default_environment_id, created, modified, created_by_id, modified_by_id;

-- name: DeleteOrganization :execrows
DELETE FROM organizations WHERE id = @id;

-- name: CreateTeam :one
INSERT INTO teams (name, description, organization_id, created_by_id, modified_by_id)
VALUES (@name, @description, @organization_id, @actor_id, @actor_id)
RETURNING id, name, description, organization_id, created, modified, created_by_id, modified_by_id;

-- name: LockTeam :one
-- 在交易中鎖住團隊並回傳最新的內容，同 LockOrganization。
SELECT id, name, description, organization_id, created, modified, created_by_id, modified_by_id
FROM teams WHERE id = @id FOR UPDATE;

-- name: UpdateTeam :one
UPDATE teams
SET name = @name, description = @description, organization_id = @organization_id,
    modified = now(), modified_by_id = @actor_id
WHERE id = @id
RETURNING id, name, description, organization_id, created, modified, created_by_id, modified_by_id;

-- name: LockOrganizationTeams :many
-- 刪除組織之前依 id 的順序鎖住它的團隊，記下各團隊最後的內容；組織要先鎖住。
SELECT id, name, description, organization_id, created, modified, created_by_id, modified_by_id
FROM teams WHERE organization_id = @organization_id ORDER BY id FOR UPDATE;

-- name: DeleteTeam :one
DELETE FROM teams WHERE id = @id
RETURNING id, name, description, organization_id, created, modified, created_by_id, modified_by_id;
