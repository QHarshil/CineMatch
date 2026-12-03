-- Item-to-item neighbours from EASE top-20 fit on MovieLens 32M
-- (research/cinematch_research/export/item_neighbors.py), loaded by
-- backend/cmd/loadneighbors. Each row says how much liking movie_id adds to
-- neighbor_id. No MovieLens rating or user is stored, only these weights,
-- which MovieLens allows for non-commercial use with the notice in
-- research/NOTICE-MovieLens.md.

create table public.item_neighbors (
  movie_id uuid not null references public.movies (id) on delete cascade,
  neighbor_id uuid not null references public.movies (id) on delete cascade,
  -- The range rejects both infinities and NaN, which Postgres sorts above
  -- every number.
  weight real not null check (weight between -1000 and 1000),
  model_version text not null check (char_length(model_version) between 1 and 60),
  primary key (movie_id, neighbor_id),
  check (movie_id <> neighbor_id)
);

create index item_neighbors_neighbor_id_idx on public.item_neighbors (neighbor_id);

-- Clients reach the weights only through fans_also_liked. RLS with no policy
-- and no table privileges keeps PostgREST from serving the table itself.
alter table public.item_neighbors enable row level security;
revoke all on public.item_neighbors from public, anon, authenticated;

-- Replaces every neighbour row in one transaction, so a failed load leaves
-- the previous model in place. Rows are {movie_id, neighbor_id, weight}; an
-- unknown title, a duplicate pair or a missing field fails the whole load.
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
  delete from public.item_neighbors;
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

revoke execute on function public.replace_item_neighbors(text, jsonb) from public, anon, authenticated;
grant execute on function public.replace_item_neighbors(text, jsonb) to service_role;

-- Collaborative retrieval for /recommend. The history is the user's 50 most
-- recently liked or watched titles, minus any they disliked, and a title's
-- score is the sum of its weights from that history, as the research harness
-- scores EASE top-20. Titles the user already interacted with are excluded,
-- as in match_movies_for_user, and only positive scores are returned.
-- similarity is the cosine to the user's taste vector, the same feature
-- Stage 1 gives the ranker, clamped to the ranker's [0, 1] range. It is 0
-- when either vector is missing, or is all zeros and pgvector returns NaN,
-- which least() would otherwise turn into 1. It is computed only for the
-- rows kept.
create or replace function public.match_movies_by_neighbors(p_user_id uuid, match_count integer default 50)
returns table (
  id uuid,
  tmdb_id integer,
  media_type text,
  title text,
  overview text,
  genres text[],
  release_year integer,
  poster_path text,
  backdrop_path text,
  vote_average numeric,
  popularity numeric,
  runtime integer,
  original_language text,
  similarity double precision,
  neighbor_score double precision
)
language sql
stable
security invoker
set search_path = public, extensions
as $$
  with history as (
    select h.movie_id
    from (
      select i.movie_id, max(i.created_at) as last_at
      from public.interactions i
      where i.user_id = p_user_id and i.type in ('like', 'watch')
      group by i.movie_id
    ) h
    where not exists (
      select 1 from public.interactions d
      where d.user_id = p_user_id and d.movie_id = h.movie_id and d.type = 'dislike'
    )
    order by h.last_at desc, h.movie_id
    limit 50
  ), scored as (
    select n.neighbor_id, sum(n.weight)::double precision as score
    from history h
    join public.item_neighbors n on n.movie_id = h.movie_id
    group by n.neighbor_id
  ), kept as (
    select s.neighbor_id, s.score
    from scored s
    where s.score > 0
      and not exists (
        select 1 from public.interactions i
        where i.user_id = p_user_id and i.movie_id = s.neighbor_id
      )
    order by s.score desc, s.neighbor_id
    limit least(greatest(coalesce(match_count, 50), 1), 150)
  )
  select m.id, m.tmdb_id, m.media_type, m.title, m.overview, m.genres,
         m.release_year, m.poster_path, m.backdrop_path, m.vote_average,
         m.popularity, m.runtime, m.original_language,
         greatest(0, least(1, coalesce(nullif(1 - (m.embedding <=> u.embedding), 'NaN'), 0)))::double precision
           as similarity,
         k.score as neighbor_score
  from kept k
  join public.movies m on m.id = k.neighbor_id
  left join public.user_embeddings u on u.user_id = p_user_id
  order by k.score desc, m.id;
$$;

revoke execute on function public.match_movies_by_neighbors(uuid, integer) from public, anon, authenticated;
grant execute on function public.match_movies_by_neighbors(uuid, integer) to service_role;

-- The "Fans also liked" rail on title pages: a title's strongest positive
-- neighbours, metadata only. SECURITY DEFINER because clients cannot read
-- item_neighbors; the count is clamped so one call stays small.
create or replace function public.fans_also_liked(seed_id uuid, match_count integer default 10)
returns table (
  id uuid,
  title text,
  genres text[],
  vote_average double precision,
  poster_path text
)
language sql
stable
security definer
set search_path = public
as $$
  select m.id, m.title, m.genres, m.vote_average::double precision, m.poster_path
  from public.item_neighbors n
  join public.movies m on m.id = n.neighbor_id
  where n.movie_id = seed_id and n.weight > 0
  order by n.weight desc, m.id
  limit least(greatest(coalesce(match_count, 10), 1), 20);
$$;

revoke execute on function public.fans_also_liked(uuid, integer) from public;
grant execute on function public.fans_also_liked(uuid, integer) to anon, authenticated, service_role;
