-- What each agent did and said, so that the user can watch it work.

create table steps (
  id bigint generated always as identity primary key,
  attempt_id bigint not null references attempts,
  at timestamptz not null,
  kind text not null check (kind in ('did', 'said')),
  text text not null,
  failed boolean not null default false
);
create index steps_by_attempt on steps (attempt_id, id);

-- Older databases call the user something else.
alter table specs drop constraint specs_author_check, alter column author set default 'user', disable trigger user;
alter table messages drop constraint messages_author_check, disable trigger user;
update specs set author = 'user' where author not in ('user', 'planner', 'server');
update messages set author = 'user' where author not in ('user', 'planner', 'auditor', 'analyst', 'balto');
alter table specs add check (author in ('user', 'planner', 'server')), enable trigger user;
alter table messages add check (author in ('user', 'planner', 'auditor', 'analyst', 'balto')), enable trigger user;
