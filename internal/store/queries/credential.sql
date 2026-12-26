-- credential（internal/core/credential、ADR 0044）。列表查詢以 internal/query 組成，不在這裡。

-- name: NextCredentialID :one
-- 密文綁定 credential 的 id（ADR 0043），所以要先取得 id 才能加密。
SELECT nextval(pg_get_serial_sequence('credentials', 'id'))::bigint AS id;

-- name: CreateCredential :one
INSERT INTO credentials (id, name, description, organization_id, credential_type_id, inputs, created_by_id, modified_by_id)
VALUES (@id, @name, @description, sqlc.narg(organization_id), @credential_type_id, @inputs, @actor_id, @actor_id)
RETURNING *;

-- name: LockCredential :one
SELECT * FROM credentials WHERE id = @id FOR UPDATE;

-- name: UpdateCredential :one
UPDATE credentials
SET name = @name, description = @description, organization_id = sqlc.narg(organization_id),
    credential_type_id = @credential_type_id, inputs = @inputs, modified = now(), modified_by_id = @actor_id
WHERE id = @id
RETURNING *;

-- name: DeleteCredential :execrows
DELETE FROM credentials WHERE id = @id;

-- name: LockOrganizationCredentials :many
-- 刪除組織之前依 id 的順序鎖住它的 credential；組織要先鎖住。
SELECT * FROM credentials WHERE organization_id = @organization_id ORDER BY id FOR UPDATE;

-- name: FirstCredentialAdmin :one
-- 個人的 credential 的擁有者：有 Credential Admin 直接指派的使用者中最早的一個，沒有時為 0。
SELECT COALESCE((
    SELECT a.user_id FROM role_user_assignments a JOIN role_definitions rd ON rd.id = a.role_definition_id
    WHERE a.content_type = 'credential' AND a.object_id = @credential_id AND rd.managed AND rd.name = 'Credential Admin'
    ORDER BY a.id LIMIT 1
), 0)::bigint AS user_id;

-- name: LockCredentialInputs :many
SELECT c.id, t.namespace, c.inputs FROM credentials c JOIN credential_types t ON t.id = c.credential_type_id
ORDER BY c.id FOR UPDATE OF c;

-- name: ReplaceCredentialInputs :exec
-- 重新加密，內容沒有改變，所以不更新 modified。
UPDATE credentials SET inputs = @inputs WHERE id = @id;
