-- name: CreateTask :one
insert into tasks (agent_id, prompt, brain, status, max_steps, max_seconds, max_cost_micro, started_at)
values ($1, $2, $3, $4, $5, $6, $7, $8) returning *;

-- name: GetTaskForOwner :one
select t.* from tasks t join agents a on a.id = t.agent_id
where t.id = $1 and t.agent_id = $2 and a.owner_id = $3;

-- name: ListTasksForOwner :many
select t.* from tasks t join agents a on a.id = t.agent_id
where t.agent_id = $1 and a.owner_id = $2 order by t.id desc limit $3;

-- name: GetTaskForAgent :one
select * from tasks where id = $1 and agent_id = $2;

-- One task per agent can be open, so the open task, if any, is always the newest.
-- name: LatestTask :one
select * from tasks where agent_id = $1 order by id desc limit 1;

-- One statement, so concurrent calls queue on the row lock and each re-checks steps < max_steps after the wait.
-- name: TakeStep :one
update tasks set steps = steps + 1, status = 'running', started_at = coalesce(started_at, sqlc.arg(now)::timestamptz)
where id = sqlc.arg(id) and status in ('queued', 'running') and steps < max_steps and cost_micro < max_cost_micro
  and (started_at is null or started_at + make_interval(secs => max_seconds) > sqlc.arg(now)::timestamptz)
returning *;

-- name: EndOpenTask :one
update tasks set status = sqlc.arg(status), summary = sqlc.arg(summary), ended_at = sqlc.arg(now)::timestamptz
where id = sqlc.arg(id) and status in ('queued', 'running') returning *;

-- name: ClaimQueuedTask :one
update tasks set status = 'running', started_at = sqlc.arg(now)::timestamptz
where agent_id = sqlc.arg(agent_id) and status = 'queued' returning *;

-- The report that reaches the cap ends the task in the same statement.
-- name: AddTaskCost :one
update tasks set cost_micro = cost_micro + sqlc.arg(cost_micro)::bigint,
  status = case when cost_micro + sqlc.arg(cost_micro)::bigint >= max_cost_micro then 'limit_reached' else status end,
  ended_at = case when cost_micro + sqlc.arg(cost_micro)::bigint >= max_cost_micro then sqlc.arg(now)::timestamptz else ended_at end
where id = sqlc.arg(id) and agent_id = sqlc.arg(agent_id) and status = 'running' returning *;

-- name: SweepOverdueTasks :many
update tasks set status = 'limit_reached', ended_at = sqlc.arg(now)::timestamptz
where status = 'running' and started_at + make_interval(secs => max_seconds) <= sqlc.arg(now)::timestamptz
returning id, agent_id;

-- name: InsertActivity :one
insert into activity (agent_id, task_id, kind, tool, input, output) values ($1, $2, $3, $4, $5, $6) returning *;

-- name: ListActivityForOwner :many
select ac.* from activity ac join agents a on a.id = ac.agent_id
where ac.agent_id = $1 and a.owner_id = $2 order by ac.id desc limit $3;

-- name: ListActivityAfter :many
select ac.* from activity ac join agents a on a.id = ac.agent_id
where ac.agent_id = $1 and a.owner_id = $2 and ac.id > sqlc.arg(after) order by ac.id limit $3;

-- What each of an agent's tasks paid, by currency: approved purchases only, so a declined, refunded or unsettled one never
-- counts, and USD and USDC are never added together. One query for any number of tasks.
-- name: SumTaskSpend :many
select task_id, currency, sum(amount_micro)::bigint as total_micro
from purchases
where agent_id = $1 and task_id = any(sqlc.arg(task_ids)::uuid[]) and status = 'approved'
group by task_id, currency order by task_id, currency;
