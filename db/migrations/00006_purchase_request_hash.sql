-- +goose Up
-- Nullable: rows from before this migration and checkout rows have no fingerprint, and replay as before (ADR 0067).
alter table purchases add column request_hash bytea;

-- +goose Down
alter table purchases drop column request_hash;
