-- Stage 2a, tasks 1 to 4: kinds of work, repos, and real agents.

alter table projects
  add column kind text not null default 'toy' check (kind in ('toy', 'go')),
  add column repo text not null default '',
  add column trunk text not null default 'main',
  add constraint code_has_a_repo check ((kind = 'toy') = (repo = ''));

-- What a worker's agents can do. An empty duty means all of them.
create table worker_can (
  worker_id bigint not null references workers,
  kind text not null,
  duty text not null,
  primary key (worker_id, kind, duty)
);

alter table workers
  add column paused text not null default '', -- why it takes no new work, if it does not
  add column paused_until timestamptz,
  add column usage jsonb not null default '{}'; -- how much of each limit is used, from 0 to 1

alter table attempts
  add column base text not null default '', -- the commit it works from
  add column doing text not null default '',
  add column cost_usd double precision not null default 0,
  add column input_tokens bigint not null default 0,
  add column cached_tokens bigint not null default 0,
  add column output_tokens bigint not null default 0,
  add column turns int not null default 0;

alter table runs add column max_attempts int; -- stop and ask the user after this many agent runs
