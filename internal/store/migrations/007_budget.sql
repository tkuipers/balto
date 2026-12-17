-- A limit on what a project may spend, in dollars at API prices. Null means none.

alter table projects add column budget_usd double precision check (budget_usd > 0);

-- What a project has spent. An agent that was stopped never said what it cost, so it
-- counts as an average one.
create function project_spent(project bigint) returns double precision language sql stable as $$
  with a as (select a.* from attempts a join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id where r.project_id = project)
  select coalesce(sum(cost_usd), 0)
    + count(*) filter (where cost_usd = 0 and outcome in ('failed', 'cancelled', 'lost', 'stopped'))
    * coalesce(avg(cost_usd) filter (where cost_usd > 0), 0) from a
$$;

-- How many more agents may start now, or null if there is no limit. What an agent
-- costs is known only at the end, so each is taken to cost as much as the dearest so
-- far, and at least a dollar (starting value).
create function project_room(project bigint) returns int language sql stable as $$
  select floor((w.budget_usd - project_spent(w.id)) / greatest(1, (select max(a.cost_usd) from attempts a
      join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id where r.project_id = w.id)))::int
    - (select count(*) from attempts a join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id
      where r.project_id = w.id and a.ended_at is null)::int
  from projects w where w.id = project and w.budget_usd is not null
$$;
