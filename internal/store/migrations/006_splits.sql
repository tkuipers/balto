-- Splitting a piece into smaller ones.

alter table pieces drop constraint pieces_state_check;
alter table pieces drop constraint pieces_kind_check;
alter table pieces
  add check (state in ('', 'talking', 'checking_spec', 'ready', 'analysing', 'handed_off', 'designing', 'building',
    'testing', 'arbitration', 'breaking', 'auditing', 'describing', 'landing', 'waiting', 'accepted', 'stuck', 'withdrawn')),
  add check (kind in ('goal', 'piece', 'plan')), -- a piece is part of a goal, or of another piece
  add column parent_id bigint,
  add column position int, -- among the pieces of its parent, from 1
  add column depth int not null default 0,
  add constraint piece_in_run unique (id, run_id),
  -- A piece is always in the same run as its parent.
  add constraint parent_in_run foreign key (parent_id, run_id) references pieces (id, run_id),
  add constraint pieces_have_parents check ((kind = 'piece') = (parent_id is not null)),
  add constraint placed check ((parent_id is null) = (position is null) and (parent_id is null) = (depth = 0));
create unique index one_position on pieces (parent_id, position);

-- Which piece waits for which. Only for earlier ones, so there can be no loops.
create table piece_after (
  piece_id bigint not null references pieces,
  after_id bigint not null references pieces,
  primary key (piece_id, after_id),
  check (after_id < piece_id)
);
create index piece_after_by_after on piece_after (after_id);

alter table plans add column split jsonb; -- null for an ordinary plan

alter table tests add column already_passes boolean not null default false; -- before the piece was built
