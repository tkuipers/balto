-- Stage 1b, tasks 1 to 3: checking tests, rulings, and planning with the user.

alter table runs drop constraint runs_status_check;
alter table runs add check (status in ('planning', 'active', 'paused', 'finished', 'cancelled'));

-- A conversation is a piece too, so that its jobs use the same queue, leases and limits.
alter table pieces drop constraint pieces_state_check;
alter table pieces
  add check (state in ('', 'talking', 'checking_spec', 'ready', 'analysing', 'handed_off', 'designing', 'building',
    'testing', 'arbitration', 'auditing', 'describing', 'landing', 'accepted', 'stuck', 'withdrawn')),
  add column kind text not null default 'goal' check (kind in ('goal', 'plan')),
  add column tests_ok boolean not null default false,
  add column audit_attempt bigint references attempts,
  add column replied boolean not null default false,
  add column signed boolean not null default false,
  add column pinned_spec bigint references specs,
  add column changes_id bigint;

alter table tests
  add column fair boolean, -- whether it asks only for what the spec says; null until checked
  add column unfair text not null default '',
  add column checked_by bigint references attempts,
  add column failed_times int not null default 0,
  add column questioned boolean not null default false,
  add column ruled boolean not null default false;

alter table verdicts add column closes jsonb not null default '[]';

create table rulings (
  attempt_id bigint not null references attempts,
  test_id bigint not null unique references tests,
  fault text not null check (fault in ('impl', 'test')),
  quote text not null,
  reason text not null,
  primary key (attempt_id, test_id)
);

alter table attempts add column seen bigint not null default 0; -- the last message this planner reply took into account

alter table specs
  add column assumptions text[] not null default '{}',
  add column author text not null default 'user' check (author in ('user', 'planner', 'server')),
  add column created_at timestamptz,
  add column signed_at timestamptz,
  add column from_spec bigint references specs;

create function signed_never_changes() returns trigger language plpgsql as $$
begin
  if tg_table_name = 'specs' then
    if old.signed_at is not null then raise exception 'a signed spec never changes'; end if;
  elsif exists (select from specs where id = new.spec_id and signed_at is not null) then
    raise exception 'a signed spec never changes';
  end if;
  return new;
end $$;
create trigger signed_specs before update on specs for each row execute function signed_never_changes();
create trigger signed_requirements before insert on requirements for each row execute function signed_never_changes();
create trigger requirements_never_change before update or delete on requirements for each row execute function never_changes();

create table conversations (
  piece_id bigint primary key references pieces,
  project_id bigint not null references projects,
  target_run bigint references runs, -- the run in progress that this will change, if any
  accepted_clashes text[] not null default '{}', -- what the user was already told, and signed off on anyway
  created_at timestamptz not null,
  closed boolean not null default false
);
create unique index one_open_conversation on conversations (project_id) where not closed;

create table messages (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  author text not null check (author in ('user', 'planner', 'auditor', 'analyst', 'balto')),
  body text not null,
  at timestamptz not null
);
create index messages_by_piece on messages (piece_id, id);
create trigger messages_never_change before update or delete on messages for each row execute function never_changes();

create table spec_checks (
  attempt_id bigint primary key references attempts,
  spec_id bigint not null references specs,
  findings jsonb not null
);

create table change_lists (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  attempt_id bigint not null unique references attempts,
  spec_id bigint not null references specs,
  items jsonb not null,
  clashes jsonb not null,
  status text not null default 'open' check (status in ('open', 'rejected', 'asked', 'done')),
  at timestamptz not null
);
alter table pieces add foreign key (changes_id) references change_lists;
