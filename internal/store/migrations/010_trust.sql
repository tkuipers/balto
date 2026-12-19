-- Trust: Balto runs nothing of a project, and lets no agent read it, until its code
-- has been checked. A project is trusted up to a commit. What Balto lands on that
-- commit is trusted too; any other commit on the trunk has to be checked first.

alter table projects
  add column trusted text not null default '', -- the newest commit that is trusted; '' if none is
  add column seen text not null default '';    -- the newest commit of the trunk that the server has seen

-- The commit that a landing was made on, so that what Balto landed can be told
-- apart from what others committed.
alter table landings add column base text not null default '';

alter table pieces drop constraint pieces_state_check;
alter table pieces add check (state in ('', 'talking', 'checking_spec', 'ready', 'analysing', 'handed_off', 'designing', 'building',
  'testing', 'arbitration', 'breaking', 'auditing', 'describing', 'landing', 'waiting', 'vetting', 'flagged', 'preparing', 'proving',
  'accepted', 'stuck', 'withdrawn'));

-- A setup piece made only to check the code of a project that has a proved
-- recipe. It is accepted when the check passes, with no recipe of its own.
alter table pieces add column check_only boolean not null default false;
alter table pieces drop constraint accepted_has_result;
alter table pieces add constraint accepted_has_result check (state <> 'accepted' or check_only
  or (result_id is not null and (description_id is not null or kind = 'setup')));

-- What a check of a project's code found. Only the user clears it.
create table concerns (
  id bigint generated always as identity primary key,
  project_id bigint not null references projects,
  piece_id bigint not null references pieces,
  attempt_id bigint not null references attempts,
  commit text not null, -- the commit that was checked
  path text not null,
  problem text not null,
  created_at timestamptz not null,
  cleared_at timestamptz -- when the user said that the project is trusted all the same
);
create index on concerns (piece_id) where cleared_at is null;
