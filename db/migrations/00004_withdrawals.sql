-- +goose Up
-- No code wrote withdrawals before this migration, so the new not-null columns need no defaults for old rows.
alter table withdrawals
  alter column status set default 'pending',
  add constraint withdrawals_status_check check (status in ('pending', 'submitted', 'confirmed', 'failed')),
  add constraint withdrawals_nonce_check check (octet_length(nonce) = 32),
  -- The idempotency link has no foreign key: idempotency rows are swept after 24 hours (ADR 0026), and this still
  -- stops a key reused after the sweep from making a second withdrawal.
  add column idempotency_key text not null,
  add constraint withdrawals_agent_id_idempotency_key_key unique (agent_id, idempotency_key),
  add column valid_before timestamptz not null,
  add column updated_at timestamptz not null default now();
create index withdrawals_agent_id_id_idx on withdrawals (agent_id, id);
create index withdrawals_open_idx on withdrawals (updated_at) where status in ('pending', 'submitted');

-- +goose Down
drop index withdrawals_open_idx;
drop index withdrawals_agent_id_id_idx;
alter table withdrawals
  drop column updated_at,
  drop column valid_before,
  drop constraint withdrawals_agent_id_idempotency_key_key,
  drop column idempotency_key,
  drop constraint withdrawals_nonce_check,
  drop constraint withdrawals_status_check,
  alter column status drop default;
