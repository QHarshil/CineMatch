-- Taste vectors and recommendation candidates are computed where the
-- embeddings live. Rebuilding a vector in Go pulled up to 100 embeddings
-- (about 1.9 MB as text) on every like, and each /recommend call shipped the
-- user's vector out and back in. Both now move only metadata.

-- Rebuilds one user's taste vector with the same rule the backend used: the
-- 100 most recent likes and watches, the newest with an embedding weighted 1
-- and each older one 0.92 times the next, averaged, then L2-normalized.
-- Removes the stored vector when nothing usable is left, which returns the
-- user to the cold-start path. Returns whether a vector is stored.
-- Two quick likes run two refreshes. Without a lock, the one that read first
-- could write last and drop the newer like from the vector. Under the lock the
-- later refresh reads after the earlier one commits.
create or replace function public.refresh_user_embedding(p_user_id uuid)
returns boolean
language plpgsql
security invoker
set search_path = public, extensions
as $$
declare
  taste vector;
begin
  perform pg_advisory_xact_lock(hashtextextended('taste-vector:' || p_user_id::text, 0));

  with recent as (
    select i.movie_id, i.created_at
    from public.interactions i
    where i.user_id = p_user_id and i.type in ('like', 'watch')
    order by i.created_at desc
    limit 100
  ), usable as (
    select m.embedding::real[] as e,
           row_number() over (order by r.created_at desc) - 1 as rank
    from recent r
    join public.movies m on m.id = r.movie_id
    where m.embedding is not null
  ), components as (
    select c.idx, sum(power(0.92, u.rank) * c.v) as v
    from usable u, unnest(u.e) with ordinality as c(v, idx)
    group by c.idx
  ), norm as (
    select sqrt(sum(v * v)) as n from components
  )
  select (array_agg((components.v / norm.n)::real order by components.idx))::vector
  into taste
  from components, norm
  where norm.n > 0;

  if taste is null then
    delete from public.user_embeddings where user_id = p_user_id;
    return false;
  end if;

  insert into public.user_embeddings (user_id, embedding, updated_at)
  values (p_user_id, taste, now())
  on conflict (user_id) do update set embedding = excluded.embedding, updated_at = excluded.updated_at;
  return true;
end;
$$;

revoke execute on function public.refresh_user_embedding(uuid) from public, anon, authenticated;
grant execute on function public.refresh_user_embedding(uuid) to service_role;

-- Load pgvector in this session so the hnsw.* settings below are registered
-- when the function is created.
do $$ begin perform '[1]'::vector; end $$;

-- Stage-1 retrieval against the user's stored taste vector, so the vector
-- never leaves the database. Titles the user already liked, disliked, watched
-- or skipped sit close to the vector and would crowd the feed, so they are
-- excluded here. When the planner uses the HNSW index, the iterative scan
-- keeps walking the graph until enough unseen titles pass the filter; a plain
-- index scan stops at ef_search (default 40) rows.
-- Returns no rows when the user has no vector, which the backend treats as
-- cold start.
create or replace function public.match_movies_for_user(p_user_id uuid, match_count integer default 50)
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
  similarity double precision
)
language sql
stable
security invoker
set search_path = public, extensions
set hnsw.iterative_scan = strict_order
set hnsw.ef_search = 100
as $$
  select m.id, m.tmdb_id, m.media_type, m.title, m.overview, m.genres,
         m.release_year, m.poster_path, m.backdrop_path, m.vote_average,
         m.popularity, m.runtime, m.original_language,
         1 - (m.embedding <=> u.embedding) as similarity
  from public.user_embeddings u
  cross join lateral (
    select n.*
    from public.movies n
    where n.embedding is not null
      and not exists (
        select 1 from public.interactions i
        where i.user_id = p_user_id and i.movie_id = n.id
      )
    order by n.embedding <=> u.embedding
    limit least(greatest(coalesce(match_count, 50), 1), 150)
  ) m
  where u.user_id = p_user_id
  order by m.embedding <=> u.embedding;
$$;

revoke execute on function public.match_movies_for_user(uuid, integer) from public, anon, authenticated;
grant execute on function public.match_movies_for_user(uuid, integer) to service_role;
