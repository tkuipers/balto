-- A server makes sure that no other has taken over as it begins each transaction,
-- in the same message, which saves a trip to the database every time.
create function fenced(mine bigint) returns void language plpgsql as $$
begin
  perform from server_epoch where epoch = mine for share;
  if not found then
    raise exception 'another server has taken over' using errcode = 'BT001';
  end if;
end $$;
