-- +goose Up
-- The hourly sweep deletes by created_at (ADR 0026).
create index idempotency_created_at_idx on idempotency (created_at);

-- +goose Down
drop index idempotency_created_at_idx;
