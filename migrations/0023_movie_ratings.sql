-- IMDb and Rotten Tomatoes scores from OMDb, read when each title page is
-- prerendered. The backend used to look them up when a page view missed its
-- cache, and crawler traffic spent OMDb's free 1,000 daily requests. go run .
-- --ratings in scripts/ fills this table, staying under that quota.
--
-- A separate table keeps these monthly writes off movies rows, whose updates
-- also update the HNSW index.

create table public.movie_ratings (
  movie_id uuid primary key references public.movies (id) on delete cascade,
  imdb_rating numeric(3, 1) check (imdb_rating between 0 and 10),
  rt_rating smallint check (rt_rating between 0 and 100),
  -- When OMDb was last asked. Both scores null means OMDb had none for the
  -- title. It is asked again once due.
  checked_at timestamptz not null default now()
);

alter table public.movie_ratings enable row level security;
create policy movie_ratings_public_read on public.movie_ratings for select using (true);
revoke insert, update, delete, truncate on public.movie_ratings from anon, authenticated;
