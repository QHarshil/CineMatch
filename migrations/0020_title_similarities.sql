-- Each title's nearest neighbours by embedding, stored when embeddings change.
-- similar_titles ran an HNSW scan on every title page render, about 600 to
-- 750 pages of the vector index per call. On the free-tier instance most of
-- that index sat in swap, so each render read it back from disk and some
-- scans hit the anon statement timeout. Reading stored rows touches a few
-- index pages. The seeder and the re-embed in scripts/ refill the table
-- after they write embeddings, and 0021 points similar_titles at it.

create table public.title_similarities (
  movie_id uuid not null references public.movies (id) on delete cascade,
  rank smallint not null check (rank between 1 and 20),
  neighbor_id uuid not null references public.movies (id) on delete cascade,
  similarity double precision not null,
  primary key (movie_id, rank),
  unique (movie_id, neighbor_id),
  check (movie_id <> neighbor_id)
);

-- Deleting a title cascades through neighbor_id.
create index title_similarities_neighbor_id_idx on public.title_similarities (neighbor_id);

-- Clients reach the rows only through similar_titles.
alter table public.title_similarities enable row level security;
revoke all on public.title_similarities from public, anon, authenticated;

-- Recomputes the top 20 neighbours of up to p_limit titles after p_after in
-- id order, or from the first title when p_after is null, and returns the
-- last id it covered, or null once no title is left. PostgREST cuts a
-- statement off at 8 s, so callers page through the catalog in small
-- batches. A title without an embedding loses its rows. The neighbour query
-- is the one similar_titles ran per request, so the stored lists match what
-- title pages showed before.
create or replace function public.refresh_title_similarities(p_after uuid, p_limit integer)
returns uuid
language plpgsql
security invoker
set search_path = public, extensions
as $$
declare
  batch uuid[];
begin
  if p_limit is null or p_limit not between 1 and 100 then
    raise exception 'p_limit must be between 1 and 100, got %', p_limit;
  end if;

  select array_agg(id order by id) into batch
  from (
    select id from public.movies
    where p_after is null or id > p_after
    order by id
    limit p_limit
  ) b;
  if batch is null then
    return null;
  end if;

  -- Readers keep the old rows until this commits; a second refresh waits.
  lock table public.title_similarities in exclusive mode;
  delete from public.title_similarities where movie_id = any(batch);
  insert into public.title_similarities (movie_id, rank, neighbor_id, similarity)
  select s.id,
         row_number() over (partition by s.id order by n.distance, n.id),
         n.id,
         1 - n.distance
  from public.movies s
  cross join lateral (
    select m.id, m.embedding <=> s.embedding as distance
    from public.movies m
    where m.embedding is not null and m.id <> s.id
    order by m.embedding <=> s.embedding
    limit 20
  ) n
  where s.id = any(batch) and s.embedding is not null;

  return batch[cardinality(batch)];
end;
$$;

revoke execute on function public.refresh_title_similarities(uuid, integer) from public, anon, authenticated;
grant execute on function public.refresh_title_similarities(uuid, integer) to service_role;
