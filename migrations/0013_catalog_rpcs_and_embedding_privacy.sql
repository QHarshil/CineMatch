-- Clients read catalog metadata, never embeddings. One anon read of every
-- movies.embedding is about 11 MB, against Supabase Free's 5 GB monthly egress,
-- so the column is closed to anon and authenticated roles. The two browser
-- features that needed it, similar titles and the genre list, run in the
-- database and return only metadata.

revoke select on public.movies from anon, authenticated;
grant select (
  id, tmdb_id, media_type, title, overview, genres, release_year, poster_path,
  backdrop_path, vote_average, popularity, runtime, original_language, created_at
) on public.movies to anon, authenticated;

-- Nearest titles to a seed title by cosine distance, seed excluded. SECURITY
-- DEFINER because callers cannot read the embedding column; the function
-- returns metadata only and clamps the count so one call stays small.
create or replace function public.similar_titles(seed_id uuid, match_count integer default 5)
returns table (
  id uuid,
  title text,
  genres text[],
  vote_average double precision,
  poster_path text,
  similarity double precision
)
language sql
stable
security definer
set search_path = public, extensions
as $$
  select m.id, m.title, m.genres, m.vote_average::double precision, m.poster_path,
         1 - (m.embedding <=> s.embedding) as similarity
  from public.movies s
  cross join lateral (
    select n.id, n.title, n.genres, n.vote_average, n.poster_path, n.embedding
    from public.movies n
    where n.embedding is not null and n.id <> s.id
    order by n.embedding <=> s.embedding
    limit least(greatest(coalesce(match_count, 5), 1), 20)
  ) m
  where s.id = seed_id and s.embedding is not null;
$$;

-- match_movies takes a query vector, which clients can no longer read, so they
-- lose it too. The deployed backend calls it as service_role until the release
-- that moves it to match_movies_for_user.
revoke execute on function public.match_movies(vector, integer) from public, anon, authenticated;
grant execute on function public.match_movies(vector, integer) to service_role;

revoke execute on function public.similar_titles(uuid, integer) from public;
grant execute on function public.similar_titles(uuid, integer) to anon, authenticated, service_role;

-- Every genre in the catalog, sorted. A client read of every row's genres hits
-- PostgREST's 1,000-row cap and misses genres past it.
create or replace function public.catalog_genres()
returns setof text
language sql
stable
security invoker
set search_path = public
as $$
  select distinct g from public.movies, unnest(genres) as g order by g;
$$;

revoke execute on function public.catalog_genres() from public;
grant execute on function public.catalog_genres() to anon, authenticated, service_role;
