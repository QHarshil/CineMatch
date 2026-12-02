-- Assertions over the migrated fixture. Each block raises on failure, and
-- run.sh stops at the first error.

-- Clients can read catalog metadata but not embeddings.
set role anon;
do $$
begin
  perform title, genres, poster_path from public.movies limit 1;
  begin
    perform embedding from public.movies limit 1;
    raise exception 'anon read movies.embedding';
  exception when insufficient_privilege then null;
  end;
end $$;
set role authenticated;
do $$
begin
  perform embedding from public.movies limit 1;
  raise exception 'authenticated read movies.embedding';
exception when insufficient_privilege then null;
end $$;

-- similar_titles: seed excluded, nearest first, count clamped to 1..20.
set role anon;
do $$
declare
  seed uuid := (select id from public.movies where tmdb_id = 1);
  no_embedding uuid := (select id from public.movies where tmdb_id = 40);
  ids uuid[];
  scores float8[];
begin
  select array_agg(id order by similarity desc), array_agg(similarity order by similarity desc)
    into ids, scores from public.similar_titles(seed, 5);
  if cardinality(ids) <> 5 then raise exception 'similar_titles returned % rows', cardinality(ids); end if;
  if seed = any(ids) then raise exception 'similar_titles returned the seed'; end if;
  if (select count(*) from public.similar_titles(seed, 999)) <> 20 then raise exception 'count not clamped to 20'; end if;
  if (select count(*) from public.similar_titles(seed, 0)) <> 1 then raise exception 'count not clamped to 1'; end if;
  if (select count(*) from public.similar_titles(seed, null)) <> 5 then raise exception 'null count is not 5'; end if;
  if (select count(*) from public.similar_titles(no_embedding, 5)) <> 0 then raise exception 'seed without embedding returned rows'; end if;
  if (select count(*) from public.similar_titles('00000000-0000-0000-0000-000000000000', 5)) <> 0 then raise exception 'unknown seed returned rows'; end if;
end $$;

-- catalog_genres: distinct and sorted.
do $$
begin
  if (select string_agg(g, ',') from public.catalog_genres() g) <> 'Comedy,Crime,Drama' then
    raise exception 'catalog_genres returned %', (select string_agg(g, ',') from public.catalog_genres() g);
  end if;
end $$;

-- Taste-vector functions are for the backend only.
do $$
begin
  begin
    perform public.refresh_user_embedding('00000000-0000-0000-0000-0000000000a1');
    raise exception 'anon ran refresh_user_embedding';
  exception when insufficient_privilege then null;
  end;
  begin
    perform * from public.match_movies_for_user('00000000-0000-0000-0000-0000000000a1', 5);
    raise exception 'anon ran match_movies_for_user';
  exception when insufficient_privilege then null;
  end;
end $$;

-- refresh_user_embedding matches a loop implementation of the backend rule:
-- 100 most recent likes and watches, the newest usable one weighted 1, each
-- older one 0.92 times the next, then L2-normalized.
set role service_role;
do $$
declare
  uid uuid := '00000000-0000-0000-0000-0000000000a1';
  acc float8[] := array_fill(0::float8, array[1536]);
  weight float8 := 1;
  norm float8 := 0;
  dot float8 := 0;
  liked record;
  stored real[];
begin
  for liked in
    select m.embedding::real[] as e
    from (
      select movie_id, created_at from public.interactions
      where user_id = uid and type in ('like', 'watch')
      order by created_at desc limit 100
    ) i
    join public.movies m on m.id = i.movie_id
    where m.embedding is not null
    order by i.created_at desc
  loop
    for k in 1..1536 loop acc[k] := acc[k] + weight * liked.e[k]; end loop;
    weight := weight * 0.92;
  end loop;
  for k in 1..1536 loop norm := norm + acc[k] * acc[k]; end loop;
  norm := sqrt(norm);

  if not public.refresh_user_embedding(uid) then raise exception 'refresh returned false for user a'; end if;
  select embedding::real[] into stored from public.user_embeddings where user_id = uid;
  for k in 1..1536 loop dot := dot + (acc[k] / norm) * stored[k]; end loop;
  if dot < 0.999999 then raise exception 'taste vector cosine % against the reference', dot; end if;
end $$;

-- No usable interactions: returns false and removes a stored vector.
do $$
declare
  uid uuid := '00000000-0000-0000-0000-0000000000a1';
begin
  if public.refresh_user_embedding('00000000-0000-0000-0000-0000000000b2') then
    raise exception 'refresh returned true for a user with no interactions';
  end if;
  begin
    delete from public.interactions where user_id = uid;
    if public.refresh_user_embedding(uid) then raise exception 'refresh returned true after likes were removed'; end if;
    if exists (select 1 from public.user_embeddings where user_id = uid) then raise exception 'stale vector kept'; end if;
    raise exception 'undo';
  exception when raise_exception then
    if sqlerrm <> 'undo' then raise; end if;
  end;
end $$;

-- match_movies_for_user returns the titles nearest the stored vector that the
-- user has not interacted with, clamps the count, and returns nothing for a
-- user without a vector.
do $$
declare
  uid uuid := '00000000-0000-0000-0000-0000000000a1';
  got uuid[];
begin
  select array_agg(id order by similarity desc) into got from public.match_movies_for_user(uid, 10);
  if got is distinct from (
    select array_agg(id order by similarity desc) from (
      select id, similarity
      from public.match_movies((select embedding from public.user_embeddings where user_id = uid), 40)
      where id not in (select movie_id from public.interactions where user_id = uid)
      order by similarity desc
      limit 10
    ) unseen
  ) then
    raise exception 'match_movies_for_user is not the nearest unseen titles';
  end if;
  if exists (
    select 1 from public.match_movies_for_user(uid, 150) c
    join public.interactions i on i.movie_id = c.id and i.user_id = uid
  ) then
    raise exception 'match_movies_for_user returned a title the user interacted with';
  end if;
  if (select count(*) from public.match_movies_for_user(uid, 0)) <> 1 then raise exception 'count not clamped to 1'; end if;
  if (select count(*) from public.match_movies_for_user(uid, null)) <> 32 then
    raise exception 'null count returned % rows, want all 32 unseen titles with embeddings',
      (select count(*) from public.match_movies_for_user(uid, null));
  end if;
  if exists (select 1 from public.match_movies_for_user('00000000-0000-0000-0000-0000000000b2', 10)) then
    raise exception 'rows for a user without a vector';
  end if;
end $$;

reset role;
