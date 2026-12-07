-- +goose Up
-- Every insert passes the configured limits; these defaults only fill rows that existed before.
alter table tasks
  add column max_steps      integer not null default 30 check (max_steps > 0),
  add column max_seconds    integer not null default 300 check (max_seconds > 0),
  add column max_cost_micro bigint not null default 500000 check (max_cost_micro > 0),
  add column summary        text not null default '',
  add constraint tasks_brain_check check (brain in ('llm', 'script', 'outside'));

-- One open task per agent (ADR 0040), so a tool call finds its task by the agent's key alone.
create unique index tasks_one_open_per_agent on tasks (agent_id) where status in ('queued', 'running');

-- The gateway's role owns activity, so a revoked grant would not hold; a trigger holds for the owner too (ADR 0041).
-- +goose StatementBegin
create function activity_insert_only() returns trigger language plpgsql as $$
begin
  raise exception 'activity is insert-only';
end;
$$;
-- +goose StatementEnd
create trigger activity_no_update_or_delete before update or delete on activity
  for each row execute function activity_insert_only();
create trigger activity_no_truncate before truncate on activity
  for each statement execute function activity_insert_only();

-- +goose Down
drop trigger activity_no_truncate on activity;
drop trigger activity_no_update_or_delete on activity;
drop function activity_insert_only();
drop index tasks_one_open_per_agent;
alter table tasks
  drop constraint tasks_brain_check,
  drop column summary,
  drop column max_cost_micro,
  drop column max_seconds,
  drop column max_steps;
