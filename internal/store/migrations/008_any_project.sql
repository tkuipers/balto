-- Any project: Balto knows no language. How a project is built and tested is its
-- recipe, which a setup piece works out and the server proves.

alter table projects drop constraint projects_kind_check;
alter table projects drop constraint code_has_a_repo;
update projects set kind = 'code' where kind = 'go';
alter table projects
  add check (kind in ('toy', 'code')),
  add constraint code_has_a_repo check ((kind = 'toy') = (repo = '')),
  add column recipe_id bigint references results, -- the recipe that was proved last
  add column recipe_base text not null default '', -- the commit it was proved on
  add column recipe_version int not null default 0;
update worker_can set kind = 'code' where kind = 'go';

alter table pieces drop constraint pieces_state_check;
alter table pieces drop constraint pieces_kind_check;
alter table pieces drop constraint accepted_has_result;
alter table pieces
  add check (state in ('', 'talking', 'checking_spec', 'ready', 'analysing', 'handed_off', 'designing', 'building',
    'testing', 'arbitration', 'breaking', 'auditing', 'describing', 'landing', 'waiting', 'preparing', 'proving',
    'accepted', 'stuck', 'withdrawn')),
  add check (kind in ('goal', 'piece', 'plan', 'setup')),
  -- A setup piece hands in a recipe, which nobody describes.
  add constraint accepted_has_result check (state <> 'accepted' or (result_id is not null and (description_id is not null or kind = 'setup')));

-- For a recipe: what the agent who found it says is wrong with the project itself.
alter table results add column failing text not null default '';

alter table test_runs drop constraint test_runs_purpose_check;
alter table test_runs add check (purpose in ('testing', 'breaking', 'audit', 'landing', 'proving'));
