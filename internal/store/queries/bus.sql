-- internal/bus 的通知（ADR 0042）。

-- name: Notify :exec
SELECT pg_notify(@channel::text, @payload::text);
