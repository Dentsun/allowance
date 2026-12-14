-- +goose Up
-- The owner's webhook (ADR 0083, ADR 0091): one for each owner, its secret sealed with the keystore's webhook-secrets purpose.
-- A new PUT replaces the row, so it makes a new secret.
create table owner_webhooks (
  owner_id   uuid primary key references owners (id),
  url        text not null check (length(url) between 1 and 2048),
  secret     bytea not null,
  created_at timestamptz not null default now()
);

-- +goose Down
drop table owner_webhooks;
