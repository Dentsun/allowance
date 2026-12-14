-- +goose Up
-- One row for each purchase change the owner's app is told about, written in the transaction of the change (ADR 0083).
-- A purchase reaches each status once, so one row per (purchase, type) is a guard in the database, not only in the code.
-- next_attempt_at stays empty until delivery exists; the delivery columns are filled by the job that sends the rows.
create table events (
  id              uuid primary key default uuidv7(),
  owner_id        uuid not null references owners (id),
  agent_id        uuid not null references agents (id),
  purchase_id     uuid not null references purchases (id),
  type            text not null check (type in (
                    'purchase.awaiting_confirmation', 'purchase.approved', 'purchase.declined',
                    'purchase.expired', 'purchase.paid_no_delivery', 'purchase.refunded')),
  payload         jsonb not null,
  created_at      timestamptz not null default now(),
  attempts        integer not null default 0 check (attempts >= 0),
  next_attempt_at timestamptz,
  delivered_at    timestamptz,
  gave_up_at      timestamptz,
  unique (purchase_id, type)
);
create index events_due_idx on events (next_attempt_at)
  where next_attempt_at is not null and delivered_at is null and gave_up_at is null;

-- +goose Down
drop table events;
