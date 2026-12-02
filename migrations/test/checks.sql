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

-- embedding_model stays out of the client column grants, and adding it left
-- the 0013 grants as they were.
reset role;
do $$
declare
  client text;
  col text;
begin
  foreach client in array array['anon', 'authenticated'] loop
    if has_column_privilege(client, 'public.movies', 'embedding_model', 'select') then
      raise exception '% can read movies.embedding_model', client;
    end if;
    foreach col in array array['id', 'tmdb_id', 'media_type', 'title', 'overview', 'genres', 'release_year',
      'poster_path', 'backdrop_path', 'vote_average', 'popularity', 'runtime', 'original_language', 'created_at'] loop
      if not has_column_privilege(client, 'public.movies', col, 'select') then
        raise exception '% lost select on movies.%', client, col;
      end if;
    end loop;
  end loop;
  if (select data_type from information_schema.columns
      where table_schema = 'public' and table_name = 'movies' and column_name = 'embedding_model') <> 'text' then
    raise exception 'movies.embedding_model is not text';
  end if;
end $$;
set role anon;
do $$
begin
  perform embedding_model from public.movies limit 1;
  raise exception 'anon read movies.embedding_model';
exception when insufficient_privilege then null;
end $$;
set role authenticated;
do $$
begin
  perform embedding_model from public.movies limit 1;
  raise exception 'authenticated read movies.embedding_model';
exception when insufficient_privilege then null;
end $$;

-- The re-embed's filter, embedding_model.is.null or embedding_model.neq.<model>
-- in PostgREST, picks every row not on the current model, including rows from
-- before 0016, so a restart skips only finished rows.
set role service_role;
do $$
declare
  pending integer[];
begin
  select array_agg(tmdb_id order by tmdb_id) into pending from public.movies
  where embedding_model is null or embedding_model <> 'gemini-embedding-001';
  if pending is distinct from (select array_agg(g) from generate_series(31, 40) g) then
    raise exception 're-embed filter selected %', pending;
  end if;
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

-- reserve_assistant_run decides model access under the global caps and holds
-- a run's tokens only when it may call the model.
do $$
declare
  uid uuid := '00000000-0000-0000-0000-0000000000a1';
  since timestamptz := now() - interval '1 day';
  res record;
  rid uuid;
begin
  rid := gen_random_uuid();
  select * into res from public.reserve_assistant_run(rid, uid, 'net-a', since, 7, 10, 'req', 'v1', 'm', 'sha', 2, 24000, 2, 50000);
  if not res.allowed or not res.model_allowed then raise exception 'first run refused: %', res; end if;
  if (select input_tokens from public.assistant_runs where id = rid) <> 24000 then raise exception 'model run did not hold its tokens'; end if;

  select * into res from public.reserve_assistant_run(gen_random_uuid(), uid, 'net-a', since, 7, 10, 'req', 'v1', 'm', 'sha', 2, 24000, 2, 50000);
  if not res.model_allowed then raise exception 'second run refused under both caps'; end if;

  -- Two runs today: the run cap of 2 is reached. The run is still counted.
  rid := gen_random_uuid();
  select * into res from public.reserve_assistant_run(rid, uid, 'net-a', since, 7, 10, 'req', 'v1', 'm', 'sha', 2, 24000, 2, 50000);
  if not res.allowed or res.model_allowed then raise exception 'run cap not applied: %', res; end if;
  if (select input_tokens from public.assistant_runs where id = rid) <> 0 then raise exception 'a search-only run held tokens'; end if;

  -- 48000 tokens held: another full hold does not fit under 50000, does under 72000.
  select * into res from public.reserve_assistant_run(gen_random_uuid(), uid, 'net-a', since, 7, 10, 'req', 'v1', 'm', 'sha', 2, 24000, 100, 50000);
  if res.model_allowed then raise exception 'token cap not applied'; end if;
  select * into res from public.reserve_assistant_run(gen_random_uuid(), uid, 'net-a', since, 7, 10, 'req', 'v1', 'm', 'sha', 2, 24000, 100, 96000);
  if not res.model_allowed then raise exception 'a run that fits the token cap was refused'; end if;

  -- An older backend sends no global limits.
  select * into res from public.reserve_assistant_run(gen_random_uuid(), uid, 'net-a', since, 7, 10, 'req', 'v1', 'm', 'sha', 2, 24000);
  if not res.allowed or not res.model_allowed then raise exception 'call without global limits refused: %', res; end if;

  -- Six runs today against a user limit of 7: one more, then refused without a row.
  select * into res from public.reserve_assistant_run(gen_random_uuid(), uid, 'net-a', since, 7, 10, 'req', 'v1', 'm', 'sha', 2, 24000, 100, 1000000);
  if not res.allowed then raise exception 'seventh run refused'; end if;
  rid := gen_random_uuid();
  select * into res from public.reserve_assistant_run(rid, uid, 'net-a', since, 7, 10, 'req', 'v1', 'm', 'sha', 2, 24000, 100, 1000000);
  if res.allowed or res.reason <> 'user' or res.model_allowed then raise exception 'user limit not applied: %', res; end if;
  if exists (select 1 from public.assistant_runs where id = rid) then raise exception 'a refused run was recorded'; end if;
end $$;

-- The time budget: a model run holds its timeout until it finishes, and the
-- model is refused once another hold no longer fits.
do $$
declare
  uid uuid := '00000000-0000-0000-0000-0000000000b2';
  since timestamptz := now() - interval '1 day';
  res record;
  rid uuid := gen_random_uuid();
begin
  select * into res from public.reserve_assistant_run(rid, uid, 'net-b', since, 10, 10, 'req', 'v1', 'm', 'sha', 2, 0, 1000, 100000000, 75000, 1000000000);
  if not res.model_allowed then raise exception 'run under the time budget refused'; end if;
  if (select latency_ms from public.assistant_runs where id = rid) <> 75000 then raise exception 'model run did not hold its timeout'; end if;
  if (select total_ms from public.assistant_usage(uid, 'net-b', since)) <> res.total_ms + 75000 then
    raise exception 'assistant_usage total_ms disagrees with the reservation';
  end if;

  -- Today's total is now res.total_ms + 75000. A budget one millisecond short
  -- of another hold refuses the model; one that fits allows it.
  select * into res from public.reserve_assistant_run(gen_random_uuid(), uid, 'net-b', since, 10, 10, 'req', 'v1', 'm', 'sha', 2, 0, 1000, 100000000, 75000,
    (select total_ms from public.assistant_usage(uid, 'net-b', since)) + 74999);
  if res.model_allowed then raise exception 'time budget not applied'; end if;
  select * into res from public.reserve_assistant_run(gen_random_uuid(), uid, 'net-b', since, 10, 10, 'req', 'v1', 'm', 'sha', 2, 0, 1000, 100000000, 75000,
    (select total_ms from public.assistant_usage(uid, 'net-b', since)) + 75000);
  if not res.model_allowed then raise exception 'a run that fits the time budget was refused'; end if;
end $$;

reset role;

-- Clients cannot run match_movies; the deployed backend still can.
do $$
begin
  if has_function_privilege('anon', 'public.match_movies(vector, integer)', 'execute')
     or has_function_privilege('authenticated', 'public.match_movies(vector, integer)', 'execute') then
    raise exception 'a client role can execute match_movies';
  end if;
  if not has_function_privilege('service_role', 'public.match_movies(vector, integer)', 'execute') then
    raise exception 'service_role cannot execute match_movies';
  end if;
end $$;
