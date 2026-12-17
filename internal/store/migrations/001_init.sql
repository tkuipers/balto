create table server_epoch (
  one boolean primary key default true check (one),
  epoch bigint not null
);
insert into server_epoch values (true, 0);

create table projects (
  id bigint generated always as identity primary key,
  name text not null unique,
  created_at timestamptz not null
);

create table runs (
  id bigint generated always as identity primary key,
  project_id bigint not null references projects,
  status text not null check (status in ('active', 'paused', 'finished', 'cancelled')),
  created_at timestamptz not null,
  finished_at timestamptz
);

create table pieces (
  id bigint generated always as identity primary key,
  run_id bigint not null references runs,
  state text not null default '' check (state in ('', 'designing', 'building', 'testing', 'auditing',
    'describing', 'landing', 'accepted', 'stuck', 'withdrawn')),
  left_state text not null default '',
  guidance text not null default '',
  failed jsonb not null default '{}',
  lost int not null default 0,
  plan_id bigint,
  plan_ok boolean not null default false,
  tests_attempt bigint,
  wrong_attempt bigint,
  result_id bigint,
  audit_ok boolean not null default false,
  judges_ok int[] not null default '{}',
  description_id bigint,
  created_at timestamptz not null,
  constraint accepted_has_result check (state <> 'accepted' or (result_id is not null and description_id is not null)),
  constraint stuck_knows_where check ((state = 'stuck') = (left_state <> ''))
);

create table specs (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  version int not null,
  title text not null,
  out_of_scope text not null default '',
  unique (piece_id, version)
);

create table requirements (
  spec_id bigint not null references specs,
  number int not null,
  text text not null,
  judged boolean not null,
  primary key (spec_id, number)
);

create table workers (
  id bigint generated always as identity primary key,
  name text not null unique,
  token_hash bytea not null unique,
  session text not null default '',
  revoked boolean not null default false,
  free int not null default 0,
  last_seen timestamptz,
  created_at timestamptz not null
);

create table worker_models (
  worker_id bigint not null references workers,
  position int not null,
  name text not null,
  family text not null,
  strength text not null check (strength in ('cheap', 'strong')),
  primary key (worker_id, position)
);

create table jobs (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  duty text not null,
  slot int not null default 0,
  status text not null default 'ready' check (status in ('ready', 'leased', 'done', 'failed', 'cancelled')),
  created_at timestamptz not null,
  ready_at timestamptz not null,
  avoid text not null default ''
);
create unique index one_live_job on jobs (piece_id, duty, slot) where status in ('ready', 'leased');
create index ready_jobs on jobs (ready_at) where status = 'ready';

create table attempts (
  id bigint generated always as identity primary key,
  job_id bigint not null references jobs,
  piece_id bigint not null references pieces,
  duty text not null,
  worker_id bigint not null references workers,
  model text not null,
  family text not null,
  strength text not null,
  independence int not null,
  token_hash bytea not null unique,
  started_at timestamptz not null,
  deadline timestamptz not null,
  listed boolean not null default false,
  blind_locked boolean not null default false,
  ended_at timestamptz,
  outcome text check (outcome in ('done', 'failed', 'cancelled', 'lost', 'outage', 'stopped')),
  reason text not null default '',
  constraint ended_has_outcome check ((ended_at is null) = (outcome is null))
);
create unique index one_live_attempt on attempts (job_id) where ended_at is null;
create index live_attempts on attempts (worker_id) where ended_at is null;
create index attempts_by_piece on attempts (piece_id, duty);

create table plans (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  attempt_id bigint not null unique references attempts,
  interface text not null,
  approach text not null,
  constraints text not null
);

create table results (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  attempt_id bigint not null unique references attempts,
  solution jsonb not null,
  created_at timestamptz not null
);

create table tests (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  attempt_id bigint not null references attempts,
  kind text not null check (kind in ('example', 'hidden', 'blind', 'targeted')),
  requirement int not null,
  body jsonb not null,
  result_id bigint references results,
  valid boolean -- whether an auditor test is usable; null until it has been tried
);
create index tests_by_piece on tests (piece_id);

create table wrong_answers (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  attempt_id bigint not null references attempts,
  requirement int not null,
  solution jsonb not null
);
create index wrong_by_attempt on wrong_answers (attempt_id);

create table descriptions (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  result_id bigint not null references results,
  attempt_id bigint not null unique references attempts,
  summary text not null,
  body text not null,
  facts jsonb
);

alter table pieces
  add foreign key (plan_id) references plans,
  add foreign key (tests_attempt) references attempts,
  add foreign key (wrong_attempt) references attempts,
  add foreign key (result_id) references results,
  add foreign key (description_id) references descriptions;

create table test_runs (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  purpose text not null check (purpose in ('testing', 'audit', 'landing')),
  result_id bigint not null references results,
  attempt_id bigint references attempts,
  tests_attempt bigint references attempts,
  status text not null default 'queued' check (status in ('queued', 'running', 'passed', 'failed', 'cancelled')),
  lease int not null default 0,
  lease_until timestamptz,
  created_at timestamptz not null,
  ended_at timestamptz
);
create index open_runs on test_runs (id) where status in ('queued', 'running');
create unique index one_server_run on test_runs (piece_id) where purpose <> 'audit' and status in ('queued', 'running');
create index runs_by_piece on test_runs (piece_id);

create table test_results (
  run_id bigint not null references test_runs,
  test_id bigint not null references tests,
  passed boolean not null,
  failure text not null default '',
  got text not null default '',
  primary key (run_id, test_id)
);

create table verdicts (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  attempt_id bigint not null unique references attempts,
  duty text not null,
  slot int not null default 0,
  passed boolean not null,
  plan_id bigint references plans,
  result_id bigint references results,
  description_id bigint references descriptions,
  evidence jsonb not null default '[]',
  reason text not null default '',
  independence int not null
);
create index verdicts_by_piece on verdicts (piece_id);

create table objections (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  raised_by bigint not null references attempts,
  body text not null,
  closed_by bigint references attempts,
  evidence text not null default '',
  constraint closed_with_evidence check ((closed_by is null) = (evidence = ''))
);
create index open_objections on objections (piece_id) where closed_by is null;

create table transitions (
  id bigint generated always as identity primary key,
  piece_id bigint not null references pieces,
  at timestamptz not null,
  event text not null,
  from_state text not null,
  to_state text not null,
  charged text not null default '',
  attempt_id bigint references attempts,
  reason text not null default '',
  detail text not null default ''
);
create index transitions_by_piece on transitions (piece_id, id);

create table tool_calls (
  attempt_id bigint not null references attempts,
  call_id text not null,
  tool text not null,
  answer jsonb not null,
  at timestamptz not null,
  primary key (attempt_id, call_id)
);

create function never_changes() returns trigger language plpgsql as $$
begin
  raise exception '% rows never change', tg_table_name;
end $$;
create trigger results_never_change before update or delete on results for each row execute function never_changes();
create trigger transitions_never_change before update or delete on transitions for each row execute function never_changes();
