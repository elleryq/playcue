-- RBAC（internal/core/rbac、ADR 0025）。列表查詢與權限的計算以 internal/query 組成，不在這裡。
-- 指派的建立要依物件類型鎖住物件，SQL 由 internal/core/rbac 組成。

-- name: CreateRoleDefinition :one
-- 自訂角色（managed 一律為 false）。permissions 由呼叫端排序、去除重複。
WITH rd AS (
    INSERT INTO role_definitions (name, description, content_type, created_by_id, modified_by_id)
    VALUES (@name, @description, sqlc.narg(content_type), @actor_id, @actor_id)
    RETURNING id, name, description, managed, content_type, created, modified, created_by_id, modified_by_id
), perms AS (
    INSERT INTO role_definition_permissions (role_definition_id, permission)
    SELECT rd.id, unnest(@permissions::text[]) FROM rd
)
SELECT rd.id, rd.name, rd.description, rd.managed, rd.content_type, rd.created, rd.modified,
    rd.created_by_id, rd.modified_by_id, @permissions::text[] AS permissions
FROM rd;

-- name: UpdateRoleDefinition :one
-- 更新自訂角色的名稱、說明與 permission；content_type 不能修改，內建角色不更新。
WITH rd AS (
    UPDATE role_definitions
    SET name = @name, description = @description, modified = now(), modified_by_id = @actor_id
    WHERE id = @id AND NOT managed
    RETURNING id, name, description, managed, content_type, created, modified, created_by_id, modified_by_id
), removed AS (
    DELETE FROM role_definition_permissions p USING rd
    WHERE p.role_definition_id = rd.id AND NOT (p.permission = ANY (@permissions::text[]))
), added AS (
    INSERT INTO role_definition_permissions (role_definition_id, permission)
    SELECT rd.id, unnest(@permissions::text[]) FROM rd
    ON CONFLICT DO NOTHING
)
SELECT rd.id, rd.name, rd.description, rd.managed, rd.content_type, rd.created, rd.modified,
    rd.created_by_id, rd.modified_by_id, @permissions::text[] AS permissions
FROM rd;

-- name: LockRoleDefinition :one
-- 修改角色前鎖住，與 ShareRoleDefinition 互斥：修改角色的 permission 與指派給團隊不會同時進行，
-- 兩邊的檢查都看得到另一邊的結果。
SELECT id FROM role_definitions WHERE id = @id FOR UPDATE;

-- name: ShareRoleDefinition :one
-- 指派給團隊前鎖住角色，見 LockRoleDefinition。
SELECT id FROM role_definitions WHERE id = @id FOR SHARE;

-- name: ShareRoleDefinitionsOfUser :many
-- 刪除使用者前鎖住他有的與他指派過的角色，見 rbac.LockUserRoles。
SELECT id FROM role_definitions WHERE id IN (
    SELECT role_definition_id FROM role_user_assignments WHERE user_id = @user_id OR created_by_id = @user_id
    UNION
    SELECT role_definition_id FROM role_team_assignments WHERE created_by_id = @user_id
) ORDER BY id FOR KEY SHARE;

-- name: RoleDefinitionHasTeamAssignments :one
SELECT EXISTS (SELECT 1 FROM role_team_assignments WHERE role_definition_id = @id);

-- name: DeleteRoleDefinition :execrows
-- 內建角色不刪除。指派以外鍵 cascade 刪除。
DELETE FROM role_definitions WHERE id = @id AND NOT managed;

-- name: DeleteUserAssignmentOf :execrows
-- 刪除使用者在物件（object_id 為 NULL 時是全域）上的角色。
DELETE FROM role_user_assignments
WHERE user_id = @user_id AND role_definition_id = @role_definition_id
    AND content_type IS NOT DISTINCT FROM sqlc.narg(content_type)
    AND object_id IS NOT DISTINCT FROM sqlc.narg(object_id);

-- name: DeleteTeamAssignmentOf :execrows
DELETE FROM role_team_assignments
WHERE team_id = @team_id AND role_definition_id = @role_definition_id
    AND content_type IS NOT DISTINCT FROM sqlc.narg(content_type)
    AND object_id IS NOT DISTINCT FROM sqlc.narg(object_id);

-- name: RoleDefinitionNameTaken :one
-- 名稱是否已被 id 以外的角色使用。DRF 的 UniqueValidator 在欄位驗證中檢查，名稱重複時不執行
-- 跨欄位的驗證（#39）；寫入時仍以 constraint 檢查，同時進行的寫入以它為準。
SELECT EXISTS (SELECT 1 FROM role_definitions WHERE name = @name AND id <> @id)::bool AS taken;
