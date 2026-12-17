-- +goose Up
-- Every event gets a number from the database (ADR 0097): delivery orders a purchase's events by it, and the read route
-- pages by it. The events already written are numbered in their old delivery order (created_at, then id); an identity
-- column cannot be written, so it becomes one only after the backfill, and its next value starts past the highest.
alter table events add column seq bigint;
update events e set seq = n.seq
from (select id, row_number() over (order by created_at, id) as seq from events) n
where e.id = n.id;
alter table events alter column seq set not null;
alter table events alter column seq add generated always as identity;
select setval(pg_get_serial_sequence('events', 'seq'), coalesce(max(seq), 0) + 1, false) from events;
alter table events add constraint events_seq_key unique (seq);
-- The read route: one owner's events after a number.
create index events_owner_seq_idx on events (owner_id, seq);

-- +goose Down
alter table events drop column seq;
