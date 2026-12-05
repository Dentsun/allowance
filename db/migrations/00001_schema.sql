-- +goose Up
create table owners (
  id               uuid primary key default uuidv7(),
  email            text not null unique check (email = lower(email) and length(email) between 3 and 254),
  password_hash    text not null,
  delivery_address text not null default '',
  created_at       timestamptz not null default now()
);

create table agents (
  id             uuid primary key default uuidv7(),
  owner_id       uuid not null references owners (id),
  name           text not null check (length(name) between 1 and 100),
  key_hash       bytea not null unique,
  key_prefix     text not null,
  wallet_address text not null unique,
  wallet_key_ref text not null,
  status         text not null default 'active' check (status in ('active', 'frozen', 'closed')),
  expires_at     timestamptz,
  created_at     timestamptz not null default now()
);
create index agents_owner_id_idx on agents (owner_id);

create table wallet_keys (
  ref        text primary key,
  agent_id   uuid not null references agents (id),
  key_enc    bytea not null,
  created_at timestamptz not null default now()
);

create table rules (
  agent_id           uuid primary key references agents (id),
  per_purchase_micro bigint not null check (per_purchase_micro >= 0),
  daily_micro        bigint not null check (daily_micro >= 0),
  any_seller         boolean not null default false,
  blocked_categories text[] not null default '{}',
  version            bigint not null default 1 check (version >= 1)
);

create table allowed_sellers (
  agent_id      uuid not null references agents (id),
  host          text not null check (host <> '' and host = lower(host)),
  merchant_id   text not null default '',
  payee_address text not null default '',
  primary key (agent_id, host)
);

create table seller_descriptors (
  host          text primary key check (host <> '' and host = lower(host)),
  merchant_id   text not null default '',
  category      text not null default '',
  payee_address text not null default '',
  deliver_to    boolean not null default false,
  api_version   text not null default '',
  fetched_at    timestamptz not null
);

create table limit_usage (
  agent_id   uuid not null references agents (id),
  usage_date date not null,
  used_micro bigint not null default 0 check (used_micro >= 0),
  primary key (agent_id, usage_date)
);

create table tasks (
  id         uuid primary key default uuidv7(),
  agent_id   uuid not null references agents (id),
  prompt     text not null,
  brain      text not null,
  status     text not null default 'queued'
             check (status in ('queued', 'running', 'done', 'stopped', 'failed', 'limit_reached')),
  steps      integer not null default 0 check (steps >= 0),
  cost_micro bigint not null default 0 check (cost_micro >= 0),
  created_at timestamptz not null default now(),
  started_at timestamptz,
  ended_at   timestamptz
);
create index tasks_agent_id_idx on tasks (agent_id);

create table purchases (
  id             uuid primary key default uuidv7(),
  agent_id       uuid not null references agents (id),
  task_id        uuid references tasks (id),
  seller_host    text not null,
  rail           text not null check (rail in ('x402', 'checkout')),
  source         text not null check (source in ('wallet', 'card')),
  dedupe_key     text not null,
  amount_micro   bigint not null check (amount_micro >= 0),
  currency       text not null,
  items          jsonb not null default '[]',
  status         text not null
                 check (status in ('reserved', 'paying', 'approved', 'declined', 'expired', 'paid_no_delivery', 'refunded')),
  reason         text not null default '',
  payment_ref    text not null default '',
  order_id       text not null default '',
  signed_payment bytea,
  raw            jsonb not null default '{}',
  created_at     timestamptz not null default now(),
  updated_at     timestamptz not null default now(),
  unique (agent_id, dedupe_key)
);

create table reservations (
  id           uuid primary key default uuidv7(),
  agent_id     uuid not null references agents (id),
  purchase_id  uuid not null unique references purchases (id),
  source       text not null check (source in ('wallet', 'card')),
  amount_micro bigint not null check (amount_micro >= 0),
  usage_date   date not null,
  status       text not null default 'reserved' check (status in ('reserved', 'committed', 'released')),
  created_at   timestamptz not null default now()
);
create index reservations_agent_id_idx on reservations (agent_id);

create table withdrawals (
  id           uuid primary key default uuidv7(),
  agent_id     uuid not null references agents (id),
  to_address   text not null,
  amount_micro bigint not null check (amount_micro > 0),
  nonce        bytea not null,
  tx_hash      text not null default '',
  status       text not null,
  created_at   timestamptz not null default now()
);

create table issuer_connections (
  id                uuid primary key default uuidv7(),
  owner_id          uuid not null references owners (id),
  issuer            text not null,
  base_url          text not null,
  client_id         text not null,
  secret_enc        bytea not null,
  issuer_account_id text not null,
  status            text not null default 'active' check (status in ('active', 'broken', 'removed')),
  checked_at        timestamptz,
  created_at        timestamptz not null default now(),
  unique (owner_id, issuer)
);

create table agent_issuer_links (
  agent_id             uuid primary key references agents (id),
  connection_id        uuid not null references issuer_connections (id),
  issuer_agent_id      text not null default '',
  card_enc             bytea,
  card_last4           text not null default '',
  card_expiry          text not null default '',
  rules_synced_version bigint not null default 0,
  onboarded_at         timestamptz,
  status               text not null default 'active' check (status in ('active', 'closing', 'closed'))
);

create table activity (
  id         uuid primary key default uuidv7(),
  agent_id   uuid not null references agents (id),
  task_id    uuid references tasks (id),
  kind       text not null,
  tool       text not null default '',
  input      jsonb not null default '{}',
  output     jsonb not null default '{}',
  created_at timestamptz not null default now()
);
create index activity_agent_id_idx on activity (agent_id, id);

-- owner_id is the all-zero UUID for a call made before an owner exists (sign-up), so it has no foreign key.
create table idempotency (
  owner_id     uuid not null,
  key          text not null check (length(key) between 1 and 255),
  route        text not null,
  request_hash bytea not null,
  status_code  integer not null default 0,
  response     bytea not null default '',
  created_at   timestamptz not null default now(),
  primary key (owner_id, key)
);

-- +goose Down
drop table idempotency, activity, agent_issuer_links, issuer_connections, withdrawals, reservations,
  purchases, tasks, limit_usage, seller_descriptors, allowed_sellers, rules, wallet_keys, agents, owners;
