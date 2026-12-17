-- +goose Up
-- Who holds an agent's wallet key, fixed when the agent is created (ADR 0099). The agents already written are
-- gateway-held. An owner-held wallet has no key reference; a gateway-held one keeps its sealed key's, and a
-- provider-held one stores <provider>:<account>.
alter table agents add column wallet_custody text not null default 'gateway'
  check (wallet_custody in ('gateway', 'owner', 'provider'));
alter table agents alter column wallet_key_ref drop not null;
alter table agents add constraint agents_wallet_key_ref_custody check ((wallet_custody = 'owner') = (wallet_key_ref is null));

-- +goose Down
-- Refused while an owner-held agent exists: its row has no key reference to restore.
alter table agents drop constraint agents_wallet_key_ref_custody;
alter table agents alter column wallet_key_ref set not null;
alter table agents drop column wallet_custody;
