-- +goose Up
-- What the issuer was last told about freezing. A freeze does not raise rules.version, so rules_synced_version alone
-- cannot say that the issuer still holds the old state.
alter table agent_issuer_links add column issuer_frozen boolean not null default false;

-- +goose Down
alter table agent_issuer_links drop column issuer_frozen;
