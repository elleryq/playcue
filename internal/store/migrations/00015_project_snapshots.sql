-- +goose Up
-- project 快照（ADR 0007、0046）。內容是 gzip 壓縮的 tar，存成 large object。

CREATE TABLE project_snapshots (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- projects 資料表由 #61 建立，屆時加上外鍵（ON DELETE CASCADE）。
    project_id bigint NOT NULL,
    -- 完整的 commit SHA。
    revision text NOT NULL,
    -- requirements 內容的雜湊，沒有時是空字串。
    requirements text NOT NULL,
    data oid NOT NULL,
    -- 壓縮後的大小與 SHA-256。
    size bigint NOT NULL,
    digest bytea NOT NULL,
    created timestamptz NOT NULL DEFAULT now(),
    last_used timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, revision, requirements)
);

-- 刪除資料列（包含之後由外鍵 cascade 刪除）時一併刪除 large object，它不會自動跟著消失。
-- +goose StatementBegin
CREATE FUNCTION project_snapshots_unlink() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM lo_unlink(OLD.data);
    RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER project_snapshots_unlink AFTER DELETE ON project_snapshots
    FOR EACH ROW EXECUTE FUNCTION project_snapshots_unlink();

-- +goose Down
DELETE FROM project_snapshots;
DROP TABLE project_snapshots;
DROP FUNCTION project_snapshots_unlink();
