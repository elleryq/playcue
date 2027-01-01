-- job template 與 job（見 internal/core/jobtemplate 與 ADR 0053）。

-- +goose Up
CREATE TABLE job_templates (
    -- 與 projects 共用 sequence，兩者的 id 不會重複，unified_job_template 才能唯一指向一個物件。
    id                       bigint PRIMARY KEY DEFAULT nextval('projects_id_seq'),
    name                     text NOT NULL,
    description              text NOT NULL DEFAULT '',
    -- project 的組織，由程式在移動 project 時一起修改；project 刪除後保留。
    organization_id          bigint NOT NULL REFERENCES organizations ON DELETE CASCADE,
    job_type                 text NOT NULL DEFAULT 'run' CHECK (job_type IN ('run', 'check')),
    inventory_id             bigint REFERENCES inventories ON DELETE SET NULL,
    project_id               bigint REFERENCES projects ON DELETE SET NULL,
    playbook                 text NOT NULL,
    scm_branch               text NOT NULL DEFAULT '',
    execution_environment_id bigint REFERENCES execution_environments ON DELETE SET NULL,
    forks                    integer NOT NULL DEFAULT 0 CHECK (forks >= 0),
    host_limit               text NOT NULL DEFAULT '',
    verbosity                integer NOT NULL DEFAULT 0 CHECK (verbosity BETWEEN 0 AND 5),
    extra_vars               text NOT NULL DEFAULT '',
    job_tags                 text NOT NULL DEFAULT '',
    skip_tags                text NOT NULL DEFAULT '',
    start_at_task            text NOT NULL DEFAULT '',
    force_handlers           boolean NOT NULL DEFAULT false,
    become_enabled           boolean NOT NULL DEFAULT false,
    diff_mode                boolean NOT NULL DEFAULT false,
    allow_simultaneous       boolean NOT NULL DEFAULT false,
    -- 秒數，0 使用設定 DEFAULT_JOB_TIMEOUT，負數沒有限制。
    timeout                  integer NOT NULL DEFAULT 0,
    ask_scm_branch_on_launch            boolean NOT NULL DEFAULT false,
    ask_diff_mode_on_launch             boolean NOT NULL DEFAULT false,
    ask_variables_on_launch             boolean NOT NULL DEFAULT false,
    ask_limit_on_launch                 boolean NOT NULL DEFAULT false,
    ask_tags_on_launch                  boolean NOT NULL DEFAULT false,
    ask_skip_tags_on_launch             boolean NOT NULL DEFAULT false,
    ask_job_type_on_launch              boolean NOT NULL DEFAULT false,
    ask_verbosity_on_launch             boolean NOT NULL DEFAULT false,
    ask_inventory_on_launch             boolean NOT NULL DEFAULT false,
    ask_credential_on_launch            boolean NOT NULL DEFAULT false,
    ask_execution_environment_on_launch boolean NOT NULL DEFAULT false,
    ask_forks_on_launch                 boolean NOT NULL DEFAULT false,
    ask_timeout_on_launch               boolean NOT NULL DEFAULT false,
    created                  timestamptz NOT NULL DEFAULT now(),
    modified                 timestamptz NOT NULL DEFAULT now(),
    created_by_id            bigint REFERENCES users ON DELETE SET NULL,
    modified_by_id           bigint REFERENCES users ON DELETE SET NULL,
    UNIQUE (organization_id, name)
);
CREATE INDEX job_templates_inventory_id_idx ON job_templates (inventory_id);
CREATE INDEX job_templates_project_id_idx ON job_templates (project_id);
CREATE INDEX job_templates_execution_environment_id_idx ON job_templates (execution_environment_id);
CREATE INDEX job_templates_created_by_id_idx ON job_templates (created_by_id);
CREATE INDEX job_templates_modified_by_id_idx ON job_templates (modified_by_id);
CREATE TRIGGER job_templates_rbac_delete AFTER DELETE ON job_templates
    FOR EACH ROW EXECUTE FUNCTION rbac_delete_object_assignments('job_template');

CREATE TABLE job_template_credentials (
    job_template_id bigint NOT NULL REFERENCES job_templates ON DELETE CASCADE,
    credential_id   bigint NOT NULL REFERENCES credentials ON DELETE CASCADE,
    PRIMARY KEY (job_template_id, credential_id)
);
CREATE INDEX job_template_credentials_credential_id_idx ON job_template_credentials (credential_id);

-- sync 的 update 只給一個 job 使用，不改變 project 目前的內容與狀態。requirements 與 scm_revision 是它的快照的識別。
ALTER TABLE project_updates ADD COLUMN sync boolean NOT NULL DEFAULT false;
ALTER TABLE project_updates ADD COLUMN requirements text NOT NULL DEFAULT '';

-- 啟動當時的設定，已經加上啟動時提供的值。id 就是 unified_jobs 的 id。
CREATE TABLE jobs (
    id                       bigint PRIMARY KEY REFERENCES unified_jobs ON DELETE CASCADE,
    job_template_id          bigint REFERENCES job_templates ON DELETE SET NULL,
    job_type                 text NOT NULL,
    inventory_id             bigint REFERENCES inventories ON DELETE SET NULL,
    project_id               bigint REFERENCES projects ON DELETE SET NULL,
    -- 使用其他 branch 時，取得內容的 update。
    project_update_id        bigint REFERENCES project_updates ON DELETE SET NULL,
    -- true 時只能使用 project_update_id 的內容；它被刪除後不可以改用 project 目前的內容。
    project_sync             boolean NOT NULL DEFAULT false,
    playbook                 text NOT NULL,
    scm_branch               text NOT NULL,
    -- 指定的 execution environment；實際使用的在 unified_jobs。
    requested_environment_id bigint REFERENCES execution_environments ON DELETE SET NULL,
    forks                    integer NOT NULL,
    host_limit               text NOT NULL,
    verbosity                integer NOT NULL,
    extra_vars               text NOT NULL,
    job_tags                 text NOT NULL,
    skip_tags                text NOT NULL,
    start_at_task            text NOT NULL,
    force_handlers           boolean NOT NULL,
    become_enabled           boolean NOT NULL,
    diff_mode                boolean NOT NULL,
    allow_simultaneous       boolean NOT NULL,
    timeout                  integer NOT NULL,
    -- 啟動時提供的值，給 relaunch 使用，也決定哪些變數標為 !unsafe。不含密碼。
    prompts                  jsonb NOT NULL DEFAULT '{}',
    -- 啟動時的 credential 數量，執行前與 job_credentials 比對，避免少了已刪除的 credential 仍然執行。
    credential_count         integer NOT NULL,
    -- 實際使用的 commit。
    scm_revision             text NOT NULL DEFAULT '',
    artifacts                jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX jobs_job_template_id_idx ON jobs (job_template_id, id);
CREATE INDEX jobs_inventory_id_idx ON jobs (inventory_id);
CREATE INDEX jobs_project_id_idx ON jobs (project_id);
CREATE INDEX jobs_project_update_id_idx ON jobs (project_update_id);
CREATE INDEX jobs_requested_environment_id_idx ON jobs (requested_environment_id);

CREATE TABLE job_credentials (
    job_id        bigint NOT NULL REFERENCES jobs ON DELETE CASCADE,
    credential_id bigint NOT NULL REFERENCES credentials ON DELETE CASCADE,
    PRIMARY KEY (job_id, credential_id)
);
CREATE INDEX job_credentials_credential_id_idx ON job_credentials (credential_id);

-- 啟動時輸入的密碼，data 是名稱與值的 JSON 的密文（ADR 0043），綁定 job 的 id。
CREATE TABLE job_passwords (
    job_id bigint PRIMARY KEY REFERENCES unified_jobs ON DELETE CASCADE,
    data   text NOT NULL
);

-- 工作不論以什麼方式結束（完成、取消、失聯、相依的工作失敗），都在同一個交易中刪除密碼。
-- +goose StatementBegin
CREATE FUNCTION job_passwords_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM job_passwords WHERE job_id = NEW.id;
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER unified_jobs_delete_passwords AFTER UPDATE OF status ON unified_jobs
    FOR EACH ROW WHEN (NEW.type = 'job' AND NEW.status IN ('successful', 'failed', 'error', 'canceled'))
    EXECUTE FUNCTION job_passwords_delete();

-- 依 host 取出最近的結果。
DROP INDEX job_host_summaries_host_id_idx;
CREATE INDEX job_host_summaries_host_id_idx ON job_host_summaries (host_id, id);

-- 角色的名稱不可重複，同 00013。
-- +goose StatementBegin
DO $$
DECLARE
    names text;
BEGIN
    SELECT string_agg(name, ', ' ORDER BY name) INTO names FROM role_definitions
    WHERE name IN ('JobTemplate Admin', 'JobTemplate Execute', 'Organization JobTemplate Admin');
    IF names IS NOT NULL THEN
        RAISE EXCEPTION 'custom role definitions use names that are now reserved: %; rename them and run migrate again', names;
    END IF;
END $$;
-- +goose StatementEnd

INSERT INTO role_definitions (name, description, managed, content_type) VALUES
    ('JobTemplate Admin', 'Has all permissions to a single job template', true, 'job_template'),
    ('JobTemplate Execute', 'Has execute permissions to a single job template', true, 'job_template'),
    ('Organization JobTemplate Admin', 'Has all permissions to job templates within an organization', true, 'organization');

INSERT INTO role_definition_permissions (role_definition_id, permission)
SELECT rd.id, p.permission
FROM role_definitions rd
JOIN (VALUES
    ('Platform Auditor', 'view_job_template'),
    ('Organization Admin', 'view_job_template'),
    ('Organization Admin', 'change_job_template'),
    ('Organization Admin', 'delete_job_template'),
    ('Organization Admin', 'execute_job_template'),
    ('JobTemplate Admin', 'view_job_template'),
    ('JobTemplate Admin', 'change_job_template'),
    ('JobTemplate Admin', 'delete_job_template'),
    ('JobTemplate Admin', 'execute_job_template'),
    ('JobTemplate Execute', 'view_job_template'),
    ('JobTemplate Execute', 'execute_job_template'),
    ('Organization JobTemplate Admin', 'view_organization'),
    ('Organization JobTemplate Admin', 'view_job_template'),
    ('Organization JobTemplate Admin', 'change_job_template'),
    ('Organization JobTemplate Admin', 'delete_job_template'),
    ('Organization JobTemplate Admin', 'execute_job_template')
) AS p (name, permission) ON p.name = rd.name
WHERE rd.managed;

-- +goose Down
DELETE FROM role_definitions WHERE managed AND name = 'Organization JobTemplate Admin';
DELETE FROM role_definitions WHERE content_type = 'job_template';
DELETE FROM role_definition_permissions WHERE permission LIKE '%\_job\_template';
DROP INDEX job_host_summaries_host_id_idx;
CREATE INDEX job_host_summaries_host_id_idx ON job_host_summaries (host_id);
DROP TRIGGER unified_jobs_delete_passwords ON unified_jobs;
DROP FUNCTION job_passwords_delete();
DROP TABLE job_passwords;
DROP TABLE job_credentials;
DELETE FROM unified_jobs WHERE type = 'job';
DROP TABLE jobs;
DELETE FROM unified_jobs WHERE id IN (SELECT id FROM project_updates WHERE sync);
ALTER TABLE project_updates DROP COLUMN requirements;
ALTER TABLE project_updates DROP COLUMN sync;
DROP TABLE job_template_credentials;
DROP TABLE job_templates;
