-- Supabase loads pg-safeupdate for API requests, which rejects a DELETE with
-- no WHERE clause, including one inside a function. The load in 0018 failed
-- with "DELETE requires a WHERE clause"; "where true" keeps the same delete.

create or replace function public.replace_item_neighbors(p_model_version text, p_neighbors jsonb)
returns integer
language plpgsql
security invoker
set search_path = public
as $$
declare
  loaded integer;
begin
  if jsonb_typeof(p_neighbors) is distinct from 'array' or jsonb_array_length(p_neighbors) = 0 then
    raise exception 'p_neighbors must be a non-empty array';
  end if;
  if jsonb_array_length(p_neighbors) > 50000 then
    raise exception 'p_neighbors has % rows, above the 50,000 cap', jsonb_array_length(p_neighbors);
  end if;

  -- Readers keep the old rows until this commits; a second load waits.
  lock table public.item_neighbors in exclusive mode;
  delete from public.item_neighbors where true;
  insert into public.item_neighbors (movie_id, neighbor_id, weight, model_version)
  select r.movie_id, r.neighbor_id, r.weight, p_model_version
  from jsonb_to_recordset(p_neighbors) as r (movie_id uuid, neighbor_id uuid, weight real);
  get diagnostics loaded = row_count;

  if exists (select 1 from public.item_neighbors group by movie_id having count(*) > 20) then
    raise exception 'a title has more than 20 neighbours';
  end if;
  return loaded;
end;
$$;
