-- +goose Up
-- One checkout profile per owner, which the gateway sends to a shop before a card payment (ADR 0074). Plain columns:
-- this is testnet, so there is no encryption at rest. Empty means not given; a partial profile may be stored.
create table owner_profiles (
  owner_id uuid primary key references owners (id),
  name text not null default '',
  email text not null default '',
  phone text not null default '',
  line_one text not null default '',
  line_two text not null default '',
  city text not null default '',
  region text not null default '',
  postal_code text not null default '',
  country text not null default '' check (country = '' or country ~ '^[A-Z]{2}$'),
  updated_at timestamptz not null default now()
);

-- +goose Down
drop table owner_profiles;
