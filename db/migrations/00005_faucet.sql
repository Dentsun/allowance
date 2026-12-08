-- +goose Up
-- One row per UTC day: granted is raised by a conditional update, so concurrent agent creations never pass the cap.
create table faucet_days (
  usage_date date primary key,
  granted integer not null default 0 check (granted >= 0)
);

-- One grant per agent at most (ADR 0055). The ID is made by the gateway, because the EIP-3009 nonce derives from it.
create table faucet_grants (
  id uuid primary key,
  agent_id uuid not null unique references agents (id),
  amount_micro bigint not null check (amount_micro > 0),
  status text not null default 'pending' check (status in ('pending', 'sent', 'confirmed', 'failed')),
  reason text not null default '',
  nonce bytea not null check (octet_length(nonce) = 32),
  tx_hash text not null default '',
  -- The day whose slot the grant holds, so a failure gives back that day's slot and not today's.
  usage_date date not null references faucet_days (usage_date),
  -- Set when the grant is signed: an unspent authorization past it can never land.
  valid_before timestamptz,
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now()
);
create index faucet_grants_open_idx on faucet_grants (updated_at) where status in ('pending', 'sent');

-- +goose Down
drop table faucet_grants;
drop table faucet_days;
