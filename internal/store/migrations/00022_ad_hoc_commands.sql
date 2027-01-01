-- ad hoc command（見 internal/core/adhoc 與 ADR 0055）。

-- +goose Up
-- 建立之後不會修改。id 就是 unified_jobs 的 id，組織（inventory 的組織）在 unified_jobs。
CREATE TABLE ad_hoc_commands (
    id                       bigint PRIMARY KEY REFERENCES unified_jobs ON DELETE CASCADE,
    job_type                 text NOT NULL CHECK (job_type IN ('run', 'check')),
    inventory_id             bigint REFERENCES inventories ON DELETE SET NULL,
    credential_id            bigint REFERENCES credentials ON DELETE SET NULL,
    -- 啟動時有沒有 credential，避免它被刪除之後仍然執行。
    has_credential           boolean NOT NULL,
    -- 指定的 execution environment；實際使用的在 unified_jobs。
    requested_environment_id bigint REFERENCES execution_environments ON DELETE SET NULL,
    host_limit               text NOT NULL,
    module_name              text NOT NULL,
    module_args              text NOT NULL,
    forks                    integer NOT NULL CHECK (forks >= 0),
    verbosity                integer NOT NULL CHECK (verbosity BETWEEN 0 AND 5),
    extra_vars               text NOT NULL,
    become_enabled           boolean NOT NULL,
    diff_mode                boolean NOT NULL
);
CREATE INDEX ad_hoc_commands_inventory_id_idx ON ad_hoc_commands (inventory_id, id);
CREATE INDEX ad_hoc_commands_credential_id_idx ON ad_hoc_commands (credential_id);
CREATE INDEX ad_hoc_commands_requested_environment_id_idx ON ad_hoc_commands (requested_environment_id);

-- 啟動時輸入的密碼也存在 job_passwords，同樣在結束時刪除。
DROP TRIGGER unified_jobs_delete_passwords ON unified_jobs;
CREATE TRIGGER unified_jobs_delete_passwords AFTER UPDATE OF status ON unified_jobs
    FOR EACH ROW WHEN (NEW.type IN ('job', 'ad_hoc_command') AND NEW.status IN ('successful', 'failed', 'error', 'canceled'))
    EXECUTE FUNCTION job_passwords_delete();

-- +goose Down
DELETE FROM unified_jobs WHERE type = 'ad_hoc_command';
DROP TRIGGER unified_jobs_delete_passwords ON unified_jobs;
CREATE TRIGGER unified_jobs_delete_passwords AFTER UPDATE OF status ON unified_jobs
    FOR EACH ROW WHEN (NEW.type = 'job' AND NEW.status IN ('successful', 'failed', 'error', 'canceled'))
    EXECUTE FUNCTION job_passwords_delete();
DROP TABLE ad_hoc_commands;
