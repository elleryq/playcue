-- project 與 project update（internal/core/project、ADR 0052）。列表查詢以 internal/query 組成，不在這裡。

-- name: CreateProject :one
INSERT INTO projects (name, description, organization_id, scm_type, scm_url, scm_branch, scm_refspec, scm_clean, scm_delete_on_update,
    scm_update_on_launch, scm_update_cache_timeout, allow_override, credential_id, default_environment_id, timeout,
    created_by_id, modified_by_id)
VALUES (@name, @description, @organization_id, @scm_type, @scm_url, @scm_branch, @scm_refspec, @scm_clean, @scm_delete_on_update,
    @scm_update_on_launch, @scm_update_cache_timeout, @allow_override, sqlc.narg(credential_id), sqlc.narg(default_environment_id),
    @timeout, sqlc.narg(actor_id), sqlc.narg(actor_id))
RETURNING *;

-- name: LockProject :one
-- 修改、刪除或啟動 update 之前鎖住；同一個 project 的 update 因此依 id 的順序建立。
SELECT * FROM projects WHERE id = @id FOR UPDATE;

-- name: UpdateProject :one
UPDATE projects
SET name = @name, description = @description, organization_id = @organization_id, scm_type = @scm_type, scm_url = @scm_url,
    scm_branch = @scm_branch, scm_refspec = @scm_refspec, scm_clean = @scm_clean, scm_delete_on_update = @scm_delete_on_update,
    scm_update_on_launch = @scm_update_on_launch, scm_update_cache_timeout = @scm_update_cache_timeout,
    allow_override = @allow_override, credential_id = sqlc.narg(credential_id),
    default_environment_id = sqlc.narg(default_environment_id), timeout = @timeout, modified = now(),
    modified_by_id = sqlc.narg(actor_id)
WHERE id = @id
RETURNING *;

-- name: DeleteProject :execrows
DELETE FROM projects WHERE id = @id;

-- name: LockOrganizationProjects :many
-- 刪除組織之前依 id 的順序鎖住它的 project；組織要先鎖住。
SELECT * FROM projects WHERE organization_id = @organization_id ORDER BY id FOR UPDATE;

-- name: CreateProjectUpdate :exec
-- sync_branch 不是 NULL 時是只給一個 job 使用的 update（ADR 0053）；它不取代既有的快照。
INSERT INTO project_updates (id, project_id, scm_type, scm_url, scm_branch, scm_refspec, scm_clean, scm_delete_on_update, credential_id,
    default_environment_id, timeout, sync)
SELECT @id, p.id, p.scm_type, p.scm_url, coalesce(sqlc.narg(sync_branch)::text, p.scm_branch), p.scm_refspec, p.scm_clean,
    p.scm_delete_on_update AND sqlc.narg(sync_branch)::text IS NULL, p.credential_id, p.default_environment_id, p.timeout,
    sqlc.narg(sync_branch)::text IS NOT NULL
FROM projects p WHERE p.id = @project_id;

-- name: GetProjectUpdate :one
SELECT * FROM project_updates WHERE id = @id;

-- name: ListActiveProjectJobs :many
-- 還沒結束的 update，以及使用這些 project 的 job。
SELECT j.id, j.type FROM unified_jobs j
WHERE j.status IN ('new', 'pending', 'waiting', 'running') AND (
    j.id IN (SELECT u.id FROM project_updates u WHERE u.project_id = ANY(@project_ids::bigint[]))
    OR j.id IN (SELECT r.id FROM jobs r WHERE r.project_id = ANY(@project_ids::bigint[])))
ORDER BY j.id;

-- name: ListBranchOverrides :many
-- 依賴 allow_override 的 job template。
SELECT id FROM job_templates WHERE project_id = @project_id::bigint AND (ask_scm_branch_on_launch OR scm_branch <> '') ORDER BY id;

-- name: LockProjectTemplates :many
SELECT id, name, inventory_id FROM job_templates WHERE project_id = @project_id::bigint ORDER BY id FOR UPDATE;

-- name: MoveProjectJobTemplates :exec
-- job template 的組織是 project 的組織。
UPDATE job_templates SET organization_id = @organization_id WHERE project_id = @project_id::bigint;

-- name: ListProjectTemplateCredentials :many
SELECT c.job_template_id, c.credential_id FROM job_template_credentials c JOIN job_templates t ON t.id = c.job_template_id
WHERE t.project_id = @project_id::bigint ORDER BY c.job_template_id, c.credential_id;

-- name: DeleteProjectUpdates :exec
-- 刪除 project 之前刪除它所有的 update，事件由刪除分割清除。
DELETE FROM unified_jobs WHERE id IN (SELECT u.id FROM project_updates u WHERE u.project_id = @project_id);

-- name: LatestProjectUpdate :one
SELECT j.id, j.status, coalesce(j.finished > now() - make_interval(secs => @cache_seconds::double precision), false)::boolean AS fresh
FROM project_updates u JOIN unified_jobs j ON j.id = u.id
WHERE u.project_id = @project_id AND NOT u.sync ORDER BY u.id DESC LIMIT 1;

-- name: SaveProjectUpdateResult :exec
UPDATE project_updates SET scm_revision = @scm_revision, requirements = @requirements WHERE id = @id;

-- name: SaveProjectResult :exec
-- 不改變 modified：不是使用者的修改。
UPDATE projects SET scm_revision = @scm_revision, requirements = @requirements, playbook_files = @playbook_files
WHERE id = @id;

-- name: ListProjectPlaybooks :one
SELECT playbook_files FROM projects WHERE id = @id;

-- name: GetProjectName :one
SELECT name, organization_id FROM projects WHERE id = @id;
