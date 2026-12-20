-- Balto's database, for SQLite. The database itself enforces these rules, so that a
-- bug in the code cannot break them: the checks on states and statuses, one live
-- job per piece and duty, and the triggers that keep results, transitions,
-- requirements, messages and signed specs from ever changing.
--
-- Times are stored as text in UTC, in one format, so that they compare as text.
-- JSON is stored as text.

-- The count that catches a replaced server: every writing transaction checks it.
create table server_epoch (
  one integer primary key check (one = 1),
  epoch integer not null
);
insert into server_epoch values (1, 0);

create table projects (
  id integer primary key autoincrement,
  name text not null unique,
  created_at timestamp not null,
  kind text not null default 'toy' check (kind in ('toy', 'code')),
  repo text not null default '',
  trunk text not null default 'main',
  budget_usd real check (budget_usd > 0), -- a limit on what it may spend, in dollars at API prices; null means none
  recipe_id integer references results, -- the recipe that was proved last
  recipe_base text not null default '', -- the commit it was proved on
  recipe_version integer not null default 0,
  trusted text not null default '', -- the newest commit that is trusted; '' if none is
  seen text not null default '', -- the newest commit of the trunk that the server has seen
  constraint code_has_a_repo check ((kind = 'toy') = (repo = ''))
);

create table runs (
  id integer primary key autoincrement,
  project_id integer not null references projects,
  status text not null check (status in ('planning', 'active', 'paused', 'finished', 'cancelled')),
  created_at timestamp not null,
  finished_at timestamp,
  max_attempts integer -- stop and ask the user after this many agent runs
);
create index runs_by_project on runs (project_id);

create table pieces (
  id integer primary key autoincrement,
  run_id integer not null references runs,
  kind text not null default 'goal' check (kind in ('goal', 'piece', 'plan', 'setup')),
  state text not null default '' check (state in ('', 'talking', 'checking_spec', 'ready', 'analysing', 'handed_off',
    'designing', 'building', 'testing', 'arbitration', 'breaking', 'auditing', 'describing', 'landing', 'waiting',
    'vetting', 'flagged', 'preparing', 'proving', 'accepted', 'stuck', 'withdrawn')),
  left_state text not null default '',
  guidance text not null default '',
  failed text not null default '{}',
  lost integer not null default 0,
  plan_id integer references plans,
  plan_ok boolean not null default false,
  tests_attempt integer references attempts,
  tests_ok boolean not null default false,
  wrong_attempt integer references attempts,
  result_id integer references results,
  audit_attempt integer references attempts,
  audit_ok boolean not null default false,
  judges_ok text not null default '[]',
  description_id integer references descriptions,
  replied boolean not null default false,
  signed boolean not null default false,
  pinned_spec integer references specs,
  changes_id integer references change_lists,
  base text not null default '', -- the commit it stands on
  stub text not null default '', -- the plan's empty functions, as a patch on that commit
  unread integer not null default 0,
  alone boolean not null default false, -- a conversation: signed off in advance, the user is asked only as a last resort
  parent_id integer,
  position integer, -- among the pieces of its parent, from 1
  depth integer not null default 0,
  check_only boolean not null default false, -- a setup piece that only checks the code
  created_at timestamp not null,
  constraint accepted_has_result check (state <> 'accepted' or check_only
    or (result_id is not null and (description_id is not null or kind = 'setup'))),
  constraint stuck_knows_where check ((state = 'stuck') = (left_state <> '')),
  constraint piece_in_run unique (id, run_id),
  -- A piece is always in the same run as its parent.
  constraint parent_in_run foreign key (parent_id, run_id) references pieces (id, run_id),
  constraint pieces_have_parents check ((kind = 'piece') = (parent_id is not null)),
  constraint placed check (((parent_id is null) = (position is null)) and ((parent_id is null) = (depth = 0)))
);
create unique index one_position on pieces (parent_id, position);
create index pieces_by_run on pieces (run_id);
create index pieces_by_parent on pieces (parent_id);
create index pieces_by_state on pieces (state);

create table specs (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  version integer not null,
  title text not null,
  out_of_scope text not null default '',
  assumptions text not null default '[]',
  author text not null default 'user' check (author in ('user', 'planner', 'server')),
  created_at timestamp,
  signed_at timestamp,
  from_spec integer references specs,
  unique (piece_id, version)
);

create table requirements (
  spec_id integer not null references specs,
  number integer not null,
  text text not null,
  judged boolean not null,
  primary key (spec_id, number)
);

create table workers (
  id integer primary key autoincrement,
  name text not null unique,
  token_hash blob not null unique,
  session text not null default '',
  revoked boolean not null default false,
  free integer not null default 0,
  last_seen timestamp,
  paused text not null default '', -- why it takes no new work, if it does not
  paused_until timestamp,
  usage text not null default '{}', -- how much of each limit is used, from 0 to 1
  created_at timestamp not null
);
create index workers_by_session on workers (session);

create table worker_models (
  worker_id integer not null references workers,
  position integer not null,
  name text not null,
  family text not null,
  strength text not null check (strength in ('cheap', 'strong')),
  primary key (worker_id, position)
);

-- What a worker's agents can do. An empty duty means all of them.
create table worker_can (
  worker_id integer not null references workers,
  kind text not null,
  duty text not null,
  primary key (worker_id, kind, duty)
);

create table jobs (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  duty text not null,
  slot integer not null default 0,
  status text not null default 'ready' check (status in ('ready', 'leased', 'done', 'failed', 'cancelled')),
  created_at timestamp not null,
  ready_at timestamp not null,
  avoid text not null default ''
);
create unique index one_live_job on jobs (piece_id, duty, slot) where status in ('ready', 'leased');
create index ready_jobs on jobs (ready_at) where status = 'ready';
create index jobs_by_piece on jobs (piece_id);

create table attempts (
  id integer primary key autoincrement,
  job_id integer not null references jobs,
  piece_id integer not null references pieces,
  duty text not null,
  worker_id integer not null references workers,
  model text not null,
  family text not null,
  strength text not null,
  independence integer not null,
  token_hash blob not null unique,
  started_at timestamp not null,
  deadline timestamp not null,
  listed boolean not null default false,
  blind_locked boolean not null default false,
  seen integer not null default 0, -- the last message this planner reply took into account
  base text not null default '', -- the commit it works from
  doing text not null default '',
  cost_usd real not null default 0,
  input_tokens integer not null default 0,
  cached_tokens integer not null default 0,
  output_tokens integer not null default 0,
  turns integer not null default 0,
  ended_at timestamp,
  outcome text check (outcome in ('done', 'failed', 'cancelled', 'lost', 'outage', 'stopped')),
  reason text not null default '',
  constraint ended_has_outcome check ((ended_at is null) = (outcome is null))
);
create unique index one_live_attempt on attempts (job_id) where ended_at is null;
create index live_attempts on attempts (worker_id) where ended_at is null;
create index attempts_by_piece on attempts (piece_id, duty);
create index attempts_by_job on attempts (job_id);
create index attempts_by_worker on attempts (worker_id);

create table plans (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  attempt_id integer not null unique references attempts,
  interface text not null,
  approach text not null,
  constraints text not null,
  patch text not null default '',
  split text -- null for an ordinary plan
);

create table results (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  attempt_id integer not null unique references attempts,
  solution text not null,
  failing text not null default '', -- for a recipe: what is wrong with the project itself
  created_at timestamp not null
);
create index results_by_piece on results (piece_id);

create table tests (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  attempt_id integer not null references attempts,
  kind text not null check (kind in ('example', 'hidden', 'blind', 'targeted')),
  requirement integer not null,
  body text not null,
  result_id integer references results,
  valid boolean, -- whether an auditor test is usable; null until it has been tried
  fair boolean, -- whether it asks only for what the spec says; null until checked
  unfair text not null default '',
  checked_by integer references attempts,
  failed_times integer not null default 0,
  questioned boolean not null default false,
  ruled boolean not null default false,
  already_passes boolean not null default false -- before the piece was built
);
create index tests_by_piece on tests (piece_id);
create index tests_by_attempt on tests (attempt_id);

create table wrong_answers (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  attempt_id integer not null references attempts,
  requirement integer not null,
  solution text not null
);
create index wrong_by_attempt on wrong_answers (attempt_id);

create table descriptions (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  result_id integer not null references results,
  attempt_id integer not null unique references attempts,
  summary text not null,
  body text not null,
  facts text
);

create table test_runs (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  purpose text not null check (purpose in ('testing', 'breaking', 'audit', 'landing', 'proving')),
  result_id integer not null references results,
  attempt_id integer references attempts,
  tests_attempt integer references attempts,
  status text not null default 'queued' check (status in ('queued', 'running', 'passed', 'failed', 'cancelled')),
  lease integer not null default 0,
  lease_until timestamp,
  created_at timestamp not null,
  ended_at timestamp
);
create index open_runs on test_runs (id) where status in ('queued', 'running');
create unique index one_server_run on test_runs (piece_id) where purpose <> 'audit' and status in ('queued', 'running');
create index runs_by_piece on test_runs (piece_id);
create index runs_by_status on test_runs (status);

create table test_results (
  run_id integer not null references test_runs,
  test_id integer not null references tests,
  passed boolean not null,
  failure text not null default '',
  got text not null default '',
  primary key (run_id, test_id)
);
create index test_results_by_test on test_results (test_id);

create table verdicts (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  attempt_id integer not null unique references attempts,
  duty text not null,
  slot integer not null default 0,
  passed boolean not null,
  plan_id integer references plans,
  result_id integer references results,
  description_id integer references descriptions,
  evidence text not null default '[]',
  closes text not null default '[]',
  reason text not null default '',
  independence integer not null
);
create index verdicts_by_piece on verdicts (piece_id);

create table objections (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  raised_by integer not null references attempts,
  body text not null,
  closed_by integer references attempts,
  evidence text not null default '',
  constraint closed_with_evidence check ((closed_by is null) = (evidence = ''))
);
create index open_objections on objections (piece_id) where closed_by is null;

create table transitions (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  at timestamp not null,
  event text not null,
  from_state text not null,
  to_state text not null,
  charged text not null default '',
  attempt_id integer references attempts,
  reason text not null default '',
  detail text not null default ''
);
create index transitions_by_piece on transitions (piece_id, id);

create table tool_calls (
  attempt_id integer not null references attempts,
  call_id text not null,
  tool text not null,
  answer text not null,
  at timestamp not null,
  primary key (attempt_id, call_id)
);

create table rulings (
  attempt_id integer not null references attempts,
  test_id integer not null unique references tests,
  fault text not null check (fault in ('impl', 'test')),
  quote text not null,
  reason text not null,
  primary key (attempt_id, test_id)
);

-- A conversation is a piece too, so that its jobs use the same queue, leases and limits.
create table conversations (
  piece_id integer primary key references pieces,
  project_id integer not null references projects,
  target_run integer references runs, -- the run in progress that this will change, if any
  accepted_clashes text not null default '[]', -- what the user was already told, and signed off on anyway
  created_at timestamp not null,
  closed boolean not null default false
);
create unique index one_open_conversation on conversations (project_id) where not closed;
create index conversations_by_project on conversations (project_id);

create table messages (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  author text not null check (author in ('user', 'planner', 'auditor', 'analyst', 'balto')),
  body text not null,
  at timestamp not null
);
create index messages_by_piece on messages (piece_id, id);

create table spec_checks (
  attempt_id integer primary key references attempts,
  spec_id integer not null references specs,
  findings text not null
);

create table change_lists (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  attempt_id integer not null unique references attempts,
  spec_id integer not null references specs,
  items text not null,
  clashes text not null,
  status text not null default 'open' check (status in ('open', 'rejected', 'asked', 'done')),
  at timestamp not null
);

-- Written before each push, so that a crash in the middle neither loses nor repeats one.
create table landings (
  id integer primary key autoincrement,
  piece_id integer not null references pieces,
  result_id integer not null references results,
  "commit" text not null,
  base text not null default '', -- the commit that it was made on
  status text not null default 'pending' check (status in ('pending', 'landed', 'moved', 'blocked')),
  detail text not null default '',
  at timestamp not null
);
create unique index one_landing on landings (piece_id) where status in ('pending', 'blocked', 'landed');
create index landings_by_piece on landings (piece_id);

-- What each agent did and said, so that the user can watch it work.
create table steps (
  id integer primary key autoincrement,
  attempt_id integer not null references attempts,
  at timestamp not null,
  kind text not null check (kind in ('did', 'said')),
  text text not null,
  failed boolean not null default false
);
create index steps_by_attempt on steps (attempt_id, id);

-- Which piece waits for which. Only for earlier ones, so there can be no loops.
create table piece_after (
  piece_id integer not null references pieces,
  after_id integer not null references pieces,
  primary key (piece_id, after_id),
  check (after_id < piece_id)
);
create index piece_after_by_after on piece_after (after_id);

-- What a check of a project's code found. Only the user clears it.
create table concerns (
  id integer primary key autoincrement,
  project_id integer not null references projects,
  piece_id integer not null references pieces,
  attempt_id integer not null references attempts,
  "commit" text not null, -- the commit that was checked
  path text not null,
  problem text not null,
  created_at timestamp not null,
  cleared_at timestamp -- when the user said that the project is trusted all the same
);
create index open_concerns on concerns (piece_id) where cleared_at is null;

create trigger results_never_change before update on results begin select raise(abort, 'results rows never change'); end;
create trigger results_never_go before delete on results begin select raise(abort, 'results rows never change'); end;
create trigger transitions_never_change before update on transitions begin select raise(abort, 'transitions rows never change'); end;
create trigger transitions_never_go before delete on transitions begin select raise(abort, 'transitions rows never change'); end;
create trigger requirements_never_change before update on requirements begin select raise(abort, 'requirements rows never change'); end;
create trigger requirements_never_go before delete on requirements begin select raise(abort, 'requirements rows never change'); end;
create trigger messages_never_change before update on messages begin select raise(abort, 'messages rows never change'); end;
create trigger messages_never_go before delete on messages begin select raise(abort, 'messages rows never change'); end;
create trigger signed_specs before update on specs when old.signed_at is not null
  begin select raise(abort, 'a signed spec never changes'); end;
create trigger signed_requirements before insert on requirements
  when exists (select 1 from specs where id = new.spec_id and signed_at is not null)
  begin select raise(abort, 'a signed spec never changes'); end;
