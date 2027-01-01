-- job template 與 job（internal/core/jobtemplate、ADR 0053）。列表查詢以 internal/query 組成，不在這裡。

-- name: ListActiveCredentialJobs :many
-- 還沒結束、使用這個 credential 的 job 與 ad hoc command；要先鎖住 credential。
SELECT j.id, j.type FROM unified_jobs j
WHERE j.status IN ('new', 'pending', 'waiting', 'running') AND (
    j.id IN (SELECT c.job_id FROM job_credentials c WHERE c.credential_id = @credential_id::bigint)
    OR j.id IN (SELECT a.id FROM ad_hoc_commands a WHERE a.credential_id = @credential_id::bigint))
ORDER BY j.id;

-- name: ListActiveInventoryJobs :many
-- 還沒結束、使用這個 inventory 的 job 與 ad hoc command；要先鎖住 inventory。
SELECT j.id, j.type FROM unified_jobs j
WHERE j.status IN ('new', 'pending', 'waiting', 'running') AND (
    j.id IN (SELECT r.id FROM jobs r WHERE r.inventory_id = @inventory_id::bigint)
    OR j.id IN (SELECT a.id FROM ad_hoc_commands a WHERE a.inventory_id = @inventory_id::bigint))
ORDER BY j.id;

-- name: CreateJobTemplate :one
INSERT INTO job_templates (name, description, organization_id, job_type, inventory_id, project_id, playbook, scm_branch,
    execution_environment_id, forks, host_limit, verbosity, extra_vars, job_tags, skip_tags, start_at_task, force_handlers,
    become_enabled, diff_mode, allow_simultaneous, timeout, ask_scm_branch_on_launch, ask_diff_mode_on_launch, ask_variables_on_launch,
    ask_limit_on_launch, ask_tags_on_launch, ask_skip_tags_on_launch, ask_job_type_on_launch, ask_verbosity_on_launch,
    ask_inventory_on_launch, ask_credential_on_launch, ask_execution_environment_on_launch, ask_forks_on_launch, ask_timeout_on_launch,
    created_by_id, modified_by_id)
VALUES (@name, @description, @organization_id, @job_type, sqlc.narg(inventory_id), sqlc.narg(project_id), @playbook, @scm_branch,
    sqlc.narg(execution_environment_id), @forks, @host_limit, @verbosity, @extra_vars, @job_tags, @skip_tags, @start_at_task, @force_handlers,
    @become_enabled, @diff_mode, @allow_simultaneous, @timeout, @ask_scm_branch_on_launch, @ask_diff_mode_on_launch, @ask_variables_on_launch,
    @ask_limit_on_launch, @ask_tags_on_launch, @ask_skip_tags_on_launch, @ask_job_type_on_launch, @ask_verbosity_on_launch,
    @ask_inventory_on_launch, @ask_credential_on_launch, @ask_execution_environment_on_launch, @ask_forks_on_launch, @ask_timeout_on_launch,
    sqlc.narg(actor_id), sqlc.narg(actor_id))
RETURNING *;

-- name: UpdateJobTemplate :one
UPDATE job_templates SET name = @name, description = @description, organization_id = @organization_id, job_type = @job_type,
    inventory_id = sqlc.narg(inventory_id), project_id = sqlc.narg(project_id), playbook = @playbook, scm_branch = @scm_branch,
    execution_environment_id = sqlc.narg(execution_environment_id), forks = @forks, host_limit = @host_limit, verbosity = @verbosity,
    extra_vars = @extra_vars, job_tags = @job_tags, skip_tags = @skip_tags, start_at_task = @start_at_task,
    force_handlers = @force_handlers, become_enabled = @become_enabled, diff_mode = @diff_mode, allow_simultaneous = @allow_simultaneous,
    timeout = @timeout, ask_scm_branch_on_launch = @ask_scm_branch_on_launch, ask_diff_mode_on_launch = @ask_diff_mode_on_launch,
    ask_variables_on_launch = @ask_variables_on_launch, ask_limit_on_launch = @ask_limit_on_launch,
    ask_tags_on_launch = @ask_tags_on_launch, ask_skip_tags_on_launch = @ask_skip_tags_on_launch,
    ask_job_type_on_launch = @ask_job_type_on_launch, ask_verbosity_on_launch = @ask_verbosity_on_launch,
    ask_inventory_on_launch = @ask_inventory_on_launch, ask_credential_on_launch = @ask_credential_on_launch,
    ask_execution_environment_on_launch = @ask_execution_environment_on_launch, ask_forks_on_launch = @ask_forks_on_launch,
    ask_timeout_on_launch = @ask_timeout_on_launch, modified = now(), modified_by_id = sqlc.narg(actor_id)
WHERE id = @id
RETURNING *;

-- name: GetJobTemplate :one
SELECT * FROM job_templates WHERE id = @id;

-- name: LockJobTemplate :one
SELECT * FROM job_templates WHERE id = @id FOR UPDATE;

-- name: ShareJobTemplate :one
-- 啟動 job 時使用：擋住修改與刪除，但可以同時啟動。
SELECT * FROM job_templates WHERE id = @id FOR SHARE;

-- name: LockOrganizationJobTemplates :many
SELECT * FROM job_templates WHERE organization_id = @organization_id ORDER BY id FOR UPDATE;

-- name: DeleteJobTemplate :execrows
DELETE FROM job_templates WHERE id = @id;

-- name: ListActiveTemplateJobs :many
SELECT j.id, j.type FROM unified_jobs j JOIN jobs r ON r.id = j.id
WHERE r.job_template_id = @job_template_id::bigint AND j.status IN ('new', 'pending', 'waiting', 'running') ORDER BY j.id;

-- name: ListActiveOrganizationJobs :many
-- 包含 ad hoc command：inventory 移到其他組織之後，它仍然屬於原本的組織。
SELECT id, type FROM unified_jobs
WHERE organization_id = @organization_id::bigint AND type IN ('job', 'ad_hoc_command') AND status IN ('new', 'pending', 'waiting', 'running') ORDER BY id;

-- name: HoldProject :one
-- 擋住 project 的修改與刪除；同步的結果仍然可以寫入。
SELECT * FROM projects WHERE id = @id FOR KEY SHARE;

-- name: KeyShareInventory :one
SELECT id FROM inventories WHERE id = @id FOR KEY SHARE;

-- name: KeyShareCredentials :many
SELECT id FROM credentials WHERE id = ANY(@ids::bigint[]) ORDER BY id FOR KEY SHARE;

-- name: ListTemplateCredentials :many
SELECT job_template_id, credential_id FROM job_template_credentials WHERE job_template_id = ANY(@ids::bigint[])
ORDER BY job_template_id, credential_id;

-- name: AddTemplateCredential :execrows
INSERT INTO job_template_credentials (job_template_id, credential_id) VALUES (@job_template_id, @credential_id) ON CONFLICT DO NOTHING;

-- name: RemoveTemplateCredential :execrows
DELETE FROM job_template_credentials WHERE job_template_id = @job_template_id AND credential_id = @credential_id;

-- name: ListRecentJobs :many
-- 每個 job template 最近的 10 個 job，給 summary_fields 使用。
SELECT x.job_template_id::bigint AS job_template_id, x.id, x.status, x.finished, x.canceled_on FROM (
    SELECT r.job_template_id, j.id, j.status, j.finished, j.canceled_on,
        row_number() OVER (PARTITION BY r.job_template_id ORDER BY j.id DESC) AS n
    FROM jobs r JOIN unified_jobs j ON j.id = r.id WHERE r.job_template_id = ANY(@ids::bigint[])
) x WHERE x.n <= 10 ORDER BY x.job_template_id, x.id DESC;

-- name: CreateJob :exec
INSERT INTO jobs (id, job_template_id, job_type, inventory_id, project_id, playbook, scm_branch, requested_environment_id, forks,
    host_limit, verbosity, extra_vars, job_tags, skip_tags, start_at_task, force_handlers, become_enabled, diff_mode, allow_simultaneous,
    timeout, prompts, credential_count)
VALUES (@id, sqlc.narg(job_template_id), @job_type, sqlc.narg(inventory_id), sqlc.narg(project_id), @playbook, @scm_branch,
    sqlc.narg(requested_environment_id), @forks, @host_limit, @verbosity, @extra_vars, @job_tags, @skip_tags, @start_at_task,
    @force_handlers, @become_enabled, @diff_mode, @allow_simultaneous, @timeout, @prompts, @credential_count);

-- name: SetJobProjectUpdate :exec
UPDATE jobs SET project_update_id = @project_update_id::bigint, project_sync = true WHERE id = @id;

-- name: AddJobCredentials :exec
INSERT INTO job_credentials (job_id, credential_id) SELECT @job_id, unnest(@credential_ids::bigint[]);

-- name: ListJobCredentials :many
SELECT job_id, credential_id FROM job_credentials WHERE job_id = ANY(@ids::bigint[]) ORDER BY job_id, credential_id;

-- name: SetJobRevision :exec
UPDATE jobs SET scm_revision = @scm_revision WHERE id = @id;

-- name: SaveJobArtifacts :exec
UPDATE jobs SET artifacts = @artifacts WHERE id = @id;

-- name: GetJobStarter :one
SELECT id, username, email, first_name, last_name FROM users WHERE id = @id;

-- name: SaveJobPasswords :exec
INSERT INTO job_passwords (job_id, data) VALUES (@job_id, @data);

-- name: GetJobPasswords :one
SELECT data FROM job_passwords WHERE job_id = @job_id;

-- name: LockJobPasswords :many
SELECT job_id, data FROM job_passwords ORDER BY job_id FOR UPDATE;

-- name: UpdateJobPasswords :exec
UPDATE job_passwords SET data = @data WHERE job_id = @job_id;

-- name: ListFailedJobHosts :many
SELECT host_name FROM job_host_summaries WHERE job_id = @job_id AND (failures > 0 OR dark > 0) ORDER BY host_name;

-- name: CountJobHosts :one
SELECT count(*) AS total, count(*) FILTER (WHERE failures > 0 OR dark > 0) AS failed FROM job_host_summaries WHERE job_id = @job_id;

-- name: ListGroupsNamed :many
SELECT name FROM groups WHERE inventory_id = @inventory_id AND name = ANY(@names::text[]) ORDER BY name;
