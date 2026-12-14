-- +goose Up
-- Confirmation (ADR 0082, ADR 0090). needs_confirmation is set when the purchase is reserved and never changes; the
-- statement that moves a purchase to paying refuses one that needs a confirmation and has none. confirm_state is the
-- sealed state a waiting purchase resumes from: it is never selected by a read.
alter table purchases drop constraint purchases_status_check;
alter table purchases add constraint purchases_status_check
  check (status in ('reserved', 'awaiting_confirmation', 'paying', 'approved', 'declined', 'expired', 'paid_no_delivery', 'refunded'));
alter table purchases
  add column needs_confirmation boolean not null default false,
  add column confirmed_at timestamptz,
  add column confirm_by timestamptz,
  add column confirm_state bytea;

-- The reconciler looks for waiting purchases past their wait.
create index purchases_awaiting_confirmation on purchases (confirm_by) where status = 'awaiting_confirmation';

-- Empty is never, 0 is always, N is "more than N" (micros). Written by its own statement, so a change to it leaves
-- rules.version alone.
alter table rules add column confirm_above_micro bigint check (confirm_above_micro >= 0);

-- +goose Down
drop index purchases_awaiting_confirmation;
alter table rules drop column confirm_above_micro;
alter table purchases
  drop column confirm_state,
  drop column confirm_by,
  drop column confirmed_at,
  drop column needs_confirmation;
alter table purchases drop constraint purchases_status_check;
alter table purchases add constraint purchases_status_check
  check (status in ('reserved', 'paying', 'approved', 'declined', 'expired', 'paid_no_delivery', 'refunded'));
