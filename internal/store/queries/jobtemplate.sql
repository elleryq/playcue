-- job template 與 job（internal/core/jobtemplate、ADR 0053）。列表查詢以 internal/query 組成，不在這裡。

-- name: ListActiveCredentialJobs :many
-- 還沒結束、使用這個 credential 的 job；要先鎖住 credential。
SELECT j.id FROM unified_jobs j JOIN job_credentials c ON c.job_id = j.id
WHERE c.credential_id = @credential_id AND j.status IN ('new', 'pending', 'waiting', 'running') ORDER BY j.id;

-- name: ListActiveInventoryJobs :many
-- 還沒結束、使用這個 inventory 的 job；要先鎖住 inventory。
SELECT j.id FROM unified_jobs j JOIN jobs r ON r.id = j.id
WHERE r.inventory_id = @inventory_id::bigint AND j.status IN ('new', 'pending', 'waiting', 'running') ORDER BY j.id;
