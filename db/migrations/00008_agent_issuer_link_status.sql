-- +goose Up
-- A link is committed as a pending intent before the issuer is called, so a crash after the issuer acted leaves a row
-- that the recovery job finishes (ADR 0070). opening_micros is the body recovery must resend; requested_at ages the
-- intent; onboard_attempts keeps the recovery limit across restarts.
alter table agent_issuer_links
  drop constraint agent_issuer_links_status_check,
  add constraint agent_issuer_links_status_check check (status in ('pending', 'active', 'closing', 'closed')),
  add column opening_micros bigint not null default 0,
  add column requested_at timestamptz,
  add column onboard_attempts integer not null default 0;

-- +goose Down
-- Fails while a pending row exists, on purpose: an intent may stand for owner money at the issuer and is never dropped
-- silently.
alter table agent_issuer_links
  drop constraint agent_issuer_links_status_check,
  add constraint agent_issuer_links_status_check check (status in ('active', 'closing', 'closed')),
  drop column opening_micros,
  drop column requested_at,
  drop column onboard_attempts;
