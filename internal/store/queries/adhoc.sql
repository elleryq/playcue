-- ad hoc command（internal/core/adhoc、ADR 0055）。列表查詢以 internal/query 組成，不在這裡。

-- name: CreateAdHocCommand :exec
INSERT INTO ad_hoc_commands (id, job_type, inventory_id, credential_id, has_credential, requested_environment_id, host_limit,
    module_name, module_args, forks, verbosity, extra_vars, become_enabled, diff_mode)
VALUES (@id, @job_type, sqlc.narg(inventory_id), sqlc.narg(credential_id), @has_credential, sqlc.narg(requested_environment_id), @host_limit,
    @module_name, @module_args, @forks, @verbosity, @extra_vars, @become_enabled, @diff_mode);

-- name: GetInventoryOrganization :one
SELECT organization_id FROM inventories WHERE id = @id;

-- name: GetInventoryName :one
SELECT name FROM inventories WHERE id = @id;
