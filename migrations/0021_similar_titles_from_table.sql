-- similar_titles reads the neighbours 0020 stores, so a title page no longer
-- scans the vector index. Apply after `go run . --refresh-similar` in
-- scripts/ has filled title_similarities, or title pages built in between get
-- an empty row. The signature and columns are unchanged, and the grants from
-- 0013 carry over.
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
set search_path = public
as $$
  select m.id, m.title, m.genres, m.vote_average::double precision, m.poster_path, t.similarity
  from public.title_similarities t
  join public.movies m on m.id = t.neighbor_id
  where t.movie_id = seed_id
  order by t.rank
  limit least(greatest(coalesce(match_count, 5), 1), 20);
$$;
