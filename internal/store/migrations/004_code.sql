-- Stage 2a, tasks 5 to 7: the loop for code, and landing.

alter table pieces drop constraint pieces_state_check;
alter table pieces
  add check (state in ('', 'talking', 'checking_spec', 'ready', 'analysing', 'handed_off', 'designing', 'building',
    'testing', 'arbitration', 'breaking', 'auditing', 'describing', 'landing', 'accepted', 'stuck', 'withdrawn')),
  add column base text not null default '', -- the commit it stands on
  add column stub text not null default '', -- the plan's empty functions, as a patch on that commit
  add column unread int not null default 0;

alter table plans add column patch text not null default '';

alter table test_runs drop constraint test_runs_purpose_check;
alter table test_runs add check (purpose in ('testing', 'breaking', 'audit', 'landing'));

-- Written before each push, so that a crash in the middle neither loses nor repeats one.
create table landings (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  result_id bigint not null references results,
  commit text not null,
  status text not null default 'pending' check (status in ('pending', 'landed', 'moved', 'blocked')),
  detail text not null default '',
  at timestamptz not null
);
create unique index one_landing on landings (piece_id) where status in ('pending', 'blocked', 'landed');
