-- 40 titles with random embeddings (title 40 has none), partway through a
-- re-embed, and two users.
-- User a has likes and watches in a known order, including a like on the
-- title without an embedding, a like and a watch on the same title, and a
-- dislike; user b has no interactions.

insert into auth.users (id, email) values
  ('00000000-0000-0000-0000-0000000000a1', 'a@example.com'),
  ('00000000-0000-0000-0000-0000000000b2', 'b@example.com');

insert into public.movies (tmdb_id, media_type, title, genres, release_year, vote_average, popularity, embedding)
select g,
       case when g % 3 = 0 then 'tv' else 'movie' end,
       'Title ' || g,
       case when g % 2 = 0 then array['Drama', 'Crime'] else array['Comedy'] end,
       2000 + g % 20,
       6.5,
       g,
       (select array_agg(random()::real - 0.5) from generate_series(1, 1536) where g > 0)::vector
from generate_series(1, 40) g;

update public.movies set embedding = null where tmdb_id = 40;

-- Mid re-embed: titles 1 to 30 carry the current model, 31 to 35 the old one,
-- and 36 to 40 were written before 0016 added the column.
update public.movies set embedding_model = 'gemini-embedding-001' where tmdb_id <= 30;
update public.movies set embedding_model = 'text-embedding-3-small' where tmdb_id between 31 and 35;

insert into public.interactions (user_id, movie_id, type, created_at)
select '00000000-0000-0000-0000-0000000000a1', m.id, t.type, now() - (t.minutes_ago || ' minutes')::interval
from (values
  (1, 'like', 10), (2, 'like', 9), (3, 'like', 8), (3, 'watch', 7), (40, 'like', 6),
  (4, 'like', 5), (5, 'like', 4), (6, 'watch', 3), (7, 'dislike', 2)
) as t(tmdb, type, minutes_ago)
join public.movies m on m.tmdb_id = t.tmdb;
