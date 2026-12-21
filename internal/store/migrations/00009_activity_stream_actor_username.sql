-- 稽核紀錄以操作者的帳號篩選（controller 的 actor__username、gateway 的 created_by__username，#82）。
-- 只有 exact 與排序使用這個索引；icontains 等仍要掃描。

-- +goose Up
CREATE INDEX activity_stream_actor_username_idx ON activity_stream (actor_username);

-- +goose Down
DROP INDEX activity_stream_actor_username_idx;
