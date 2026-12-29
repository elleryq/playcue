-- execution environment（internal/core/executionenv、ADR 0050）。列表查詢以 internal/query 組成，不在這裡。

-- name: CreateExecutionEnvironment :one
INSERT INTO execution_environments (name, description, organization_id, image, credential_id, pull, created_by_id, modified_by_id)
VALUES (@name, @description, sqlc.narg(organization_id), @image, sqlc.narg(credential_id), @pull, @actor_id, @actor_id)
RETURNING *;

-- name: LockExecutionEnvironment :one
-- 修改或刪除之前鎖住；用 FOR UPDATE 的原因同 LockOrganization。
SELECT * FROM execution_environments WHERE id = @id FOR UPDATE;

-- name: KeyShareExecutionEnvironment :one
-- 在交易中擋住 execution environment 被刪除，給設為組織的預設之前使用。
SELECT id FROM execution_environments WHERE id = @id FOR KEY SHARE;

-- name: UpdateExecutionEnvironment :one
UPDATE execution_environments
SET name = @name, description = @description, organization_id = sqlc.narg(organization_id), image = @image,
    credential_id = sqlc.narg(credential_id), pull = @pull, modified = now(), modified_by_id = @actor_id
WHERE id = @id
RETURNING *;

-- name: DeleteExecutionEnvironment :execrows
DELETE FROM execution_environments WHERE id = @id;

-- name: LockOrganizationsUsingEnvironment :many
-- 刪除 execution environment 會清除以它為預設的組織的欄位，所以要先鎖住這些組織（鎖的順序是組織在前）。
SELECT id FROM organizations WHERE default_environment_id = @environment_id ORDER BY id FOR NO KEY UPDATE;

-- name: LockOrganizationExecutionEnvironments :many
-- 刪除組織之前依 id 的順序鎖住它的 execution environment；組織要先鎖住。
SELECT * FROM execution_environments WHERE organization_id = @organization_id ORDER BY id FOR UPDATE;

-- name: ShareCredentialNamespace :one
-- 在交易中擋住 credential 被刪除，並回傳它的類型。
SELECT t.namespace FROM credentials c JOIN credential_types t ON t.id = c.credential_type_id
WHERE c.id = @id FOR KEY SHARE OF c;
