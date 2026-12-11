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

-- title_similarities: clients cannot read or write the table or run the
-- refresh.
reset role;
do $$
declare
  client text;
begin
  foreach client in array array['anon', 'authenticated'] loop
    if has_table_privilege(client, 'public.title_similarities', 'select')
       or has_table_privilege(client, 'public.title_similarities', 'insert')
       or has_table_privilege(client, 'public.title_similarities', 'update')
       or has_table_privilege(client, 'public.title_similarities', 'delete') then
      raise exception '% has a privilege on title_similarities', client;
    end if;
    if has_function_privilege(client, 'public.refresh_title_similarities(uuid, integer)', 'execute') then
      raise exception '% can execute refresh_title_similarities', client;
    end if;
  end loop;
  if not has_function_privilege('service_role', 'public.refresh_title_similarities(uuid, integer)', 'execute') then
    raise exception 'service_role cannot execute refresh_title_similarities';
  end if;
  if not (select relrowsecurity from pg_class where oid = 'public.title_similarities'::regclass) then
    raise exception 'title_similarities has RLS off';
  end if;
end $$;

-- Paging 7 titles at a time covers the 40 titles in 6 batches and then
-- returns null. Each of the 39 titles with an embedding gets its 20 nearest
-- by cosine distance, ranked 1 to 20 with similarity 1 - distance; title 40
-- has none. Ordering by distance and then id keeps the HNSW index out of the
-- reference query, so it is exact.
set role service_role;
do $$
declare
  after uuid;
  last_id uuid;
  batches integer := 0;
  wrong integer;
begin
  loop
    last_id := public.refresh_title_similarities(after, 7);
    exit when last_id is null;
    batches := batches + 1;
    after := last_id;
  end loop;
  if batches <> 6 then raise exception '% batches for 40 titles at 7 a batch, want 6', batches; end if;
  if (select count(*) from public.title_similarities) <> 39 * 20 then
    raise exception 'title_similarities has % rows, want 780', (select count(*) from public.title_similarities);
  end if;
  if exists (select 1 from public.title_similarities t join public.movies m on m.id = t.movie_id where m.tmdb_id = 40) then
    raise exception 'the title without an embedding got neighbours';
  end if;

  select count(*) into wrong
  from public.movies s
  where s.embedding is not null
    and (select array_agg(t.neighbor_id order by t.rank) from public.title_similarities t where t.movie_id = s.id)
        is distinct from
        (select array_agg(e.id order by e.distance, e.id)
         from (select m.id, m.embedding <=> s.embedding as distance
               from public.movies m
               where m.embedding is not null and m.id <> s.id
               order by m.embedding <=> s.embedding, m.id
               limit 20) e);
  if wrong > 0 then raise exception '% titles have neighbours that are not their 20 nearest', wrong; end if;

  select count(*) into wrong
  from public.title_similarities t
  join public.movies a on a.id = t.movie_id
  join public.movies b on b.id = t.neighbor_id
  where abs(t.similarity - (1 - (a.embedding <=> b.embedding))) > 1e-9;
  if wrong > 0 then raise exception '% stored similarities are not 1 - cosine distance', wrong; end if;

  if public.refresh_title_similarities(after, 7) is not null then
    raise exception 'a refresh past the last title returned an id';
  end if;
end $$;

-- A refresh replaces stale rows: title 1 copies title 2's vector and title 3
-- loses its own, so 2 becomes 1's nearest at similarity 1 and 3 drops out of
-- every list. Both vectors are restored for the checks that follow.
create temporary table saved_vectors as
  select id, embedding from public.movies where tmdb_id in (1, 3);
do $$
declare
  t1 uuid := (select id from public.movies where tmdb_id = 1);
  t2 uuid := (select id from public.movies where tmdb_id = 2);
  t3 uuid := (select id from public.movies where tmdb_id = 3);
  after uuid;
  last_id uuid;
  nearest record;
begin
  update public.movies set embedding = (select embedding from public.movies where id = t2) where id = t1;
  update public.movies set embedding = null where id = t3;
  loop
    last_id := public.refresh_title_similarities(after, 50);
    exit when last_id is null;
    after := last_id;
  end loop;
  select neighbor_id, similarity into nearest from public.title_similarities where movie_id = t1 and rank = 1;
  if nearest.neighbor_id <> t2 or abs(nearest.similarity - 1) > 1e-6 then
    raise exception 'after the refresh title 1''s nearest is % at %', nearest.neighbor_id, nearest.similarity;
  end if;
  if exists (select 1 from public.title_similarities where t3 in (movie_id, neighbor_id)) then
    raise exception 'title 3 kept rows after losing its embedding';
  end if;
  if (select count(*) from public.title_similarities) <> 38 * 20 then
    raise exception 'title_similarities has % rows after the refresh, want 760', (select count(*) from public.title_similarities);
  end if;

  update public.movies m set embedding = s.embedding from saved_vectors s where m.id = s.id;
  after := null;
  loop
    last_id := public.refresh_title_similarities(after, 50);
    exit when last_id is null;
    after := last_id;
  end loop;
  if (select count(*) from public.title_similarities) <> 39 * 20 then
    raise exception 'restoring the vectors did not restore 780 rows';
  end if;
end $$;
drop table saved_vectors;

-- The batch size stays between 1 and 100.
do $$
declare
  bad_limit integer;
begin
  foreach bad_limit in array array[0, 101, null] loop
    begin
      perform public.refresh_title_similarities(null, bad_limit);
      raise exception 'p_limit % was accepted', bad_limit;
    exception when others then
      if sqlerrm not like 'p_limit must be between 1 and 100%' then raise; end if;
    end;
  end loop;
end $$;

-- similar_titles returns the stored neighbours in rank order.
do $$
declare
  seed uuid := (select id from public.movies where tmdb_id = 1);
begin
  if (select array_agg(id order by ord) from public.similar_titles(seed, 20) with ordinality as s(id, title, genres, vote_average, poster_path, similarity, ord))
     is distinct from (select array_agg(neighbor_id order by rank) from public.title_similarities where movie_id = seed) then
    raise exception 'similar_titles does not follow the stored ranks';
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

-- 0017 preference facets. Clients read their own rows and the vocabulary and
-- write nothing; the functions are for the backend only.
do $$
declare
  fn text;
begin
  foreach fn in array array[
    'public.upsert_preference_facet(uuid, text, uuid, text, text, uuid, text, text, real, text, uuid, integer)',
    'public.active_preference_facets(uuid, uuid)', 'public.delete_preference_facet(uuid, uuid)',
    'public.clear_preference_facets(uuid, text, uuid)', 'public.keep_preference_facet(uuid, uuid)',
    'public.purge_expired_session_facets()'] loop
    if has_function_privilege('anon', fn, 'execute') or has_function_privilege('authenticated', fn, 'execute') then
      raise exception 'a client role can execute %', fn;
    end if;
    if not has_function_privilege('service_role', fn, 'execute') then
      raise exception 'service_role cannot execute %', fn;
    end if;
  end loop;
end $$;

set role service_role;
do $$
declare
  a uuid := '00000000-0000-0000-0000-0000000000a1';
  conv uuid := '00000000-0000-0000-0000-00000000c001';
  res record;
  first_id uuid;
  n integer;
begin
  select * into res from public.upsert_preference_facet(a, 'persistent', null, 'genre', 'horror', null, 'avoid', 'strong', 1, 'stated');
  if res.status <> 'created' then raise exception 'first write: %', res; end if;
  first_id := res.facet_id;

  select * into res from public.upsert_preference_facet(a, 'persistent', null, 'genre', 'horror', null, 'avoid', 'strong', 1, 'stated');
  if res.status <> 'unchanged' or res.facet_id <> first_id then raise exception 'repeat write: %', res; end if;

  -- An inferred write never replaces a stated one, even in the other polarity.
  select * into res from public.upsert_preference_facet(a, 'session', conv, 'genre', 'horror', null, 'avoid', 'strong', 1, 'stated');
  select * into res from public.upsert_preference_facet(a, 'session', conv, 'genre', 'horror', null, 'prefer', 'mild', 0.4, 'inferred');
  if res.status <> 'unchanged' then raise exception 'inferred replaced stated: %', res; end if;

  -- A stated change of polarity is a correction and supersedes the old row.
  select * into res from public.upsert_preference_facet(a, 'persistent', null, 'genre', 'horror', null, 'prefer', 'mild', 1, 'stated');
  if res.status <> 'updated' then raise exception 'correction: %', res; end if;
  if (select source from public.preference_facets where id = res.facet_id) <> 'corrected' then
    raise exception 'polarity change not stored as corrected';
  end if;
  if (select superseded_by from public.preference_facets where id = first_id) <> res.facet_id then
    raise exception 'old row not superseded';
  end if;
  if (select count(*) from public.active_preference_facets(a, conv) where facet = 'genre' and value = 'horror') <> 2 then
    raise exception 'active facets should hold one saved and one session horror row';
  end if;

  -- Session facets from another conversation stay out.
  if exists (select 1 from public.active_preference_facets(a, gen_random_uuid()) where scope = 'session') then
    raise exception 'another conversation''s session facets were returned';
  end if;

  -- Deleting the active row removes the row it replaced.
  if not public.delete_preference_facet(a, res.facet_id) then raise exception 'delete returned false'; end if;
  if exists (select 1 from public.preference_facets where id = first_id) then raise exception 'history survived delete'; end if;
  if public.delete_preference_facet('00000000-0000-0000-0000-0000000000b2', (select id from public.preference_facets where user_id = a limit 1)) then
    raise exception 'user b deleted user a''s facet';
  end if;

  -- A title facet names a catalog title.
  select * into res from public.upsert_preference_facet(a, 'persistent', null, 'title', null,
    (select id from public.movies where tmdb_id = 2), 'avoid', 'strong', 1, 'stated');
  if res.status <> 'created' or (select title from public.active_preference_facets(a) where facet = 'title') <> 'Title 2' then
    raise exception 'title facet: %', res;
  end if;

  -- Caps: 30 saved and 20 per conversation; a capped write leaves nothing.
  perform public.clear_preference_facets(a);
  insert into public.preference_facets (user_id, scope, facet, value, polarity, strength, source)
  select a, 'persistent', facet, value, 'prefer', 'mild', 'stated'
  from public.preference_vocab where facet in ('genre', 'language') order by facet, value limit 30;
  select * into res from public.upsert_preference_facet(a, 'persistent', null, 'era', '1980s', null, 'prefer', 'mild', 1, 'stated');
  if res.status <> 'limit' or res.facet_id is not null then raise exception 'saved cap not applied: %', res; end if;
  if (select count(*) from public.preference_facets where user_id = a and facet = 'era') <> 0 then raise exception 'capped write stored a row'; end if;
  insert into public.preference_facets (user_id, scope, conversation_id, expires_at, facet, value, polarity, strength, source)
  select a, 'session', conv, now() + interval '1 hour', facet, value, 'prefer', 'mild', 'inferred'
  from public.preference_vocab where facet = 'genre' order by value limit 20;
  select * into res from public.upsert_preference_facet(a, 'session', conv, 'era', '1980s', null, 'prefer', 'mild', 1, 'stated');
  if res.status <> 'limit' then raise exception 'session cap not applied: %', res; end if;
  select * into res from public.upsert_preference_facet(a, 'session', gen_random_uuid(), 'era', '1980s', null, 'prefer', 'mild', 1, 'stated');
  if res.status <> 'created' then raise exception 'another conversation counted toward the cap: %', res; end if;

  -- Expired session rows are invisible, free their key, and are purged.
  perform public.clear_preference_facets(a);
  select * into res from public.upsert_preference_facet(a, 'session', conv, 'runtime', 'le90', null, 'prefer', 'strong', 1, 'stated');
  if (select expires_at from public.preference_facets where id = res.facet_id) not between now() + interval '23 hours' and now() + interval '25 hours' then
    raise exception 'session row does not expire in 24 hours';
  end if;
  update public.preference_facets set expires_at = now() - interval '1 minute' where id = res.facet_id;
  if exists (select 1 from public.active_preference_facets(a, conv)) then raise exception 'expired session facet returned'; end if;
  if public.purge_expired_session_facets() <> 1 then raise exception 'purge did not remove the expired row'; end if;
  select * into res from public.upsert_preference_facet(a, 'session', conv, 'runtime', 'le90', null, 'prefer', 'strong', 1, 'stated');
  update public.preference_facets set expires_at = now() - interval '1 minute' where id = res.facet_id;
  select * into res from public.upsert_preference_facet(a, 'session', conv, 'runtime', 'le90', null, 'prefer', 'strong', 1, 'stated');
  if res.status <> 'created' then raise exception 'an expired row blocked its key: %', res; end if;

  -- Keeping a session facet saves it as stated and removes the session row.
  select * into res from public.upsert_preference_facet(a, 'session', conv, 'language', 'ko', null, 'prefer', 'mild', 0.5, 'inferred');
  first_id := res.facet_id;
  select * into res from public.keep_preference_facet(a, first_id);
  if res.status <> 'created' then raise exception 'keep: %', res; end if;
  if exists (select 1 from public.preference_facets where id = first_id) then raise exception 'kept session row remained'; end if;
  if (select source || '/' || scope from public.preference_facets where id = res.facet_id) <> 'stated/persistent' then
    raise exception 'kept facet is not a stated saved facet';
  end if;
  select * into res from public.upsert_preference_facet(a, 'session', conv, 'language', 'ja', null, 'prefer', 'mild', 1, 'stated');
  select count(*) into n from public.keep_preference_facet('00000000-0000-0000-0000-0000000000b2', res.facet_id);
  if n <> 0 or exists (select 1 from public.preference_facets where user_id = '00000000-0000-0000-0000-0000000000b2')
     or not exists (select 1 from public.preference_facets where id = res.facet_id) then
    raise exception 'keep worked on another user''s row';
  end if;
  perform public.clear_preference_facets(a);
end $$;

-- Constraints reject what the functions must never store.
do $$
declare
  a uuid := '00000000-0000-0000-0000-0000000000a1';
  attempt text;
begin
  foreach attempt in array array[
    $q$select public.upsert_preference_facet('00000000-0000-0000-0000-0000000000a1', 'persistent', null, 'genre', 'sludge', null, 'prefer', 'mild', 1, 'stated')$q$,
    $q$select public.upsert_preference_facet('00000000-0000-0000-0000-0000000000a1', 'persistent', null, 'mood', 'dark', null, 'prefer', 'mild', 1, 'stated')$q$,
    $q$select public.upsert_preference_facet('00000000-0000-0000-0000-0000000000a1', 'persistent', null, 'genre', 'horror', null, 'avoid', 'mild', 1, 'inferred')$q$,
    $q$select public.upsert_preference_facet('00000000-0000-0000-0000-0000000000a1', 'session', null, 'genre', 'horror', null, 'avoid', 'mild', 1, 'stated')$q$,
    $q$select public.upsert_preference_facet('00000000-0000-0000-0000-0000000000a1', 'persistent', null, 'runtime', 'le90', null, 'avoid', 'mild', 1, 'stated')$q$,
    $q$select public.upsert_preference_facet('00000000-0000-0000-0000-0000000000a1', 'persistent', null, 'title', 'Oldboy', null, 'prefer', 'mild', 1, 'stated')$q$,
    $q$select public.upsert_preference_facet('00000000-0000-0000-0000-0000000000a1', 'persistent', null, 'genre', 'horror', null, 'avoid', 'always', 1, 'stated')$q$,
    $q$update public.assistant_runs set policy_features = '{"n_candidates": "six"}' where id = (select id from public.assistant_runs limit 1)$q$,
    $q$update public.assistant_runs set policy_features = '[1, 2]' where id = (select id from public.assistant_runs limit 1)$q$,
    $q$update public.assistant_runs set policy_action = 'shrug' where id = (select id from public.assistant_runs limit 1)$q$
  ] loop
    begin
      execute attempt;
      raise exception 'accepted: %', attempt;
    exception
      when check_violation or foreign_key_violation or not_null_violation then null;
    end;
  end loop;
  if exists (select 1 from public.preference_facets where user_id = a) then raise exception 'a rejected write left a row'; end if;
  update public.assistant_runs set policy_features = '{"n_candidates": 12, "top_gap": 0.08}', policy_action = 'ask',
    policy_propensity = 0.4, policy_version = 'clarify-v1', conversation_id = gen_random_uuid(), turn_index = 2
  where id = (select id from public.assistant_runs limit 1);
end $$;

-- Facets never reach the taste vector.
do $$
declare
  a uuid := '00000000-0000-0000-0000-0000000000a1';
  before_vec vector;
begin
  perform public.refresh_user_embedding(a);
  select embedding into before_vec from public.user_embeddings where user_id = a;
  if before_vec is null then raise exception 'user a has no taste vector to compare'; end if;
  perform public.upsert_preference_facet(a, 'persistent', null, 'genre', 'comedy', null, 'avoid', 'must', 1, 'stated');
  perform public.upsert_preference_facet(a, 'persistent', null, 'title', null, (select id from public.movies where tmdb_id = 9), 'prefer', 'strong', 1, 'stated');
  perform public.refresh_user_embedding(a);
  if (select embedding from public.user_embeddings where user_id = a) <> before_vec then
    raise exception 'facets changed the taste vector';
  end if;
end $$;

-- Under RLS, people see only their own facets and cannot write any.
reset role;
do $$ begin perform set_config('request.jwt.claim.sub', '00000000-0000-0000-0000-0000000000a1', false); end $$;
set role authenticated;
do $$
begin
  if (select count(*) from public.preference_facets) <> 2 then raise exception 'user a does not see their facets'; end if;
  if (select count(*) from public.preference_vocab) < 50 then raise exception 'vocabulary not readable'; end if;
  begin
    insert into public.preference_facets (user_id, scope, facet, value, polarity, strength, source)
    values ('00000000-0000-0000-0000-0000000000a1', 'persistent', 'genre', 'drama', 'prefer', 'mild', 'stated');
    raise exception 'client inserted a facet';
  exception when insufficient_privilege then null;
  end;
  begin
    update public.preference_facets set strength = 'must';
    raise exception 'client updated a facet';
  exception when insufficient_privilege then null;
  end;
  begin
    delete from public.preference_facets;
    raise exception 'client deleted a facet';
  exception when insufficient_privilege then null;
  end;
  begin
    insert into public.preference_vocab values ('genre', 'sludge');
    raise exception 'client extended the vocabulary';
  exception when insufficient_privilege then null;
  end;
end $$;
reset role;
do $$ begin perform set_config('request.jwt.claim.sub', '00000000-0000-0000-0000-0000000000b2', false); end $$;
set role authenticated;
do $$
begin
  if exists (select 1 from public.preference_facets) then raise exception 'user b sees user a''s facets'; end if;
end $$;
reset role;
do $$ begin perform set_config('request.jwt.claim.sub', '', false); end $$;

-- item_neighbors: clients cannot read or write the table or call the load and
-- retrieval functions; they can call fans_also_liked.
reset role;
do $$
declare
  fn text;
  client text;
begin
  foreach client in array array['anon', 'authenticated'] loop
    if has_table_privilege(client, 'public.item_neighbors', 'select')
       or has_table_privilege(client, 'public.item_neighbors', 'insert')
       or has_table_privilege(client, 'public.item_neighbors', 'update')
       or has_table_privilege(client, 'public.item_neighbors', 'delete') then
      raise exception '% has a privilege on item_neighbors', client;
    end if;
    foreach fn in array array['public.replace_item_neighbors(text, jsonb)',
      'public.match_movies_by_neighbors(uuid, integer)'] loop
      if has_function_privilege(client, fn, 'execute') then
        raise exception '% can execute %', client, fn;
      end if;
    end loop;
    if not has_function_privilege(client, 'public.fans_also_liked(uuid, integer)', 'execute') then
      raise exception '% cannot execute fans_also_liked', client;
    end if;
  end loop;
  foreach fn in array array['public.replace_item_neighbors(text, jsonb)',
    'public.match_movies_by_neighbors(uuid, integer)', 'public.fans_also_liked(uuid, integer)'] loop
    if not has_function_privilege('service_role', fn, 'execute') then
      raise exception 'service_role cannot execute %', fn;
    end if;
  end loop;
  if not (select relrowsecurity from pg_class where oid = 'public.item_neighbors'::regclass) then
    raise exception 'item_neighbors has RLS off';
  end if;
end $$;

-- User a liked 1, 2, 3, 40, 4, 5, watched 3 and 6, and disliked 7; a watch
-- of 7 is added here so the dislike has to win. The weights below give known
-- sums: 10 = 0.5 + 0.1, 11 = 0.2 + 0.4, 12 = 0.3, 13 = 0.25 (from a watch),
-- 16 = 0.05 (from the title with no embedding). 14 comes only from the
-- disliked 7, 15 sums to -0.1, and 2 and 7 are titles user a already
-- interacted with, so none of the three is returned.
set role service_role;
insert into public.interactions (user_id, movie_id, type, created_at)
select '00000000-0000-0000-0000-0000000000a1', id, 'watch', now() from public.movies where tmdb_id = 7;
create temporary table neighbor_load (movie integer, neighbor integer, weight real);
insert into neighbor_load values
  (1, 10, 0.5), (1, 11, 0.2), (1, 7, 0.8), (1, 2, 0.6), (2, 10, 0.1), (2, 12, 0.3),
  (3, 11, 0.4), (6, 13, 0.25), (7, 14, 0.9), (4, 15, 0.1), (5, 15, -0.2), (40, 16, 0.05);
do $$
declare
  rows jsonb;
  loaded integer;
  got jsonb;
  bad record;
begin
  select jsonb_agg(jsonb_build_object('movie_id', a.id, 'neighbor_id', b.id, 'weight', l.weight))
  into rows
  from neighbor_load l
  join public.movies a on a.tmdb_id = l.movie
  join public.movies b on b.tmdb_id = l.neighbor;
  loaded := public.replace_item_neighbors('ease-top20-test-1', rows);
  if loaded <> 12 then raise exception 'loaded % neighbour rows, want 12', loaded; end if;

  select jsonb_object_agg(m.tmdb_id, round(r.neighbor_score::numeric, 4))
  into got
  from public.match_movies_by_neighbors('00000000-0000-0000-0000-0000000000a1') r
  join public.movies m on m.id = r.id;
  if got <> '{"10": 0.6, "11": 0.6, "12": 0.3, "13": 0.25, "16": 0.05}'::jsonb then
    raise exception 'neighbour scores for user a: %', got;
  end if;

  -- Ordered by score; similarity is the clamped cosine to the taste vector.
  for bad in
    select r.*, lag(r.neighbor_score) over (order by r.ordinality) as previous_score,
           greatest(0, least(1, 1 - (m.embedding <=> u.embedding))) as want_similarity
    from public.match_movies_by_neighbors('00000000-0000-0000-0000-0000000000a1') with ordinality as r
    join public.movies m on m.id = r.id
    cross join public.user_embeddings u
    where u.user_id = '00000000-0000-0000-0000-0000000000a1'
  loop
    if bad.previous_score < bad.neighbor_score then raise exception 'neighbour results out of order'; end if;
    if abs(bad.similarity - bad.want_similarity) > 1e-6 then
      raise exception 'similarity % for %, want %', bad.similarity, bad.title, bad.want_similarity;
    end if;
  end loop;

  -- Fixed cases for the clamp: 10 points away from the taste vector (cosine
  -- -1), 11 along it (1), and 12 is all zeros, where pgvector returns NaN.
  create temporary table saved_embeddings on commit drop as
    select id, embedding from public.movies where tmdb_id in (10, 11, 12);
  update public.movies m set embedding = (
    select (array_agg(-v order by n))::vector
    from public.user_embeddings u, unnest(u.embedding::real[]) with ordinality as e(v, n)
    where u.user_id = '00000000-0000-0000-0000-0000000000a1')
  where m.tmdb_id = 10;
  update public.movies m set embedding = u.embedding
  from public.user_embeddings u
  where u.user_id = '00000000-0000-0000-0000-0000000000a1' and m.tmdb_id = 11;
  update public.movies set embedding = array_fill(0::real, array[1536])::vector where tmdb_id = 12;
  select jsonb_object_agg(m.tmdb_id, round(r.similarity::numeric, 4))
  into got
  from public.match_movies_by_neighbors('00000000-0000-0000-0000-0000000000a1') r
  join public.movies m on m.id = r.id
  where m.tmdb_id in (10, 11, 12);
  if got <> '{"10": 0, "11": 1, "12": 0}'::jsonb then
    raise exception 'clamped similarities: %', got;
  end if;
  update public.movies m set embedding = s.embedding from saved_embeddings s where m.id = s.id;

  -- The limit keeps the best scores: 10 and 11 at 0.6.
  if (select array_agg(m.tmdb_id order by m.tmdb_id)
      from public.match_movies_by_neighbors('00000000-0000-0000-0000-0000000000a1', 2) r
      join public.movies m on m.id = r.id) is distinct from array[10, 11] then
    raise exception 'match_count 2 did not keep the two best scores';
  end if;
  if exists (select 1 from public.match_movies_by_neighbors('00000000-0000-0000-0000-0000000000b2')) then
    raise exception 'a user with no history got neighbour results';
  end if;
  -- With no taste vector the similarity is 0, not null.
  delete from public.user_embeddings where user_id = '00000000-0000-0000-0000-0000000000a1';
  if (select count(*) from public.match_movies_by_neighbors('00000000-0000-0000-0000-0000000000a1')) <> 5
     or exists (select 1 from public.match_movies_by_neighbors('00000000-0000-0000-0000-0000000000a1')
                where similarity is distinct from 0) then
    raise exception 'without a taste vector the results changed or similarity is not 0';
  end if;
  perform public.refresh_user_embedding('00000000-0000-0000-0000-0000000000a1');
  delete from public.interactions
  where user_id = '00000000-0000-0000-0000-0000000000a1' and type = 'watch'
    and movie_id = (select id from public.movies where tmdb_id = 7);
end $$;

-- A load that fails leaves the previous model in place.
do $$
declare
  good jsonb := (select jsonb_agg(jsonb_build_object('movie_id', movie_id, 'neighbor_id', neighbor_id, 'weight', weight))
                 from public.item_neighbors);
  t1 uuid := (select id from public.movies where tmdb_id = 1);
  t2 uuid := (select id from public.movies where tmdb_id = 2);
  attempt jsonb;
  attempts jsonb[] := array[
    -- an unknown title
    jsonb_build_array(jsonb_build_object('movie_id', t1, 'neighbor_id', gen_random_uuid(), 'weight', 0.1)),
    -- a duplicate pair
    jsonb_build_array(jsonb_build_object('movie_id', t1, 'neighbor_id', t2, 'weight', 0.1),
                      jsonb_build_object('movie_id', t1, 'neighbor_id', t2, 'weight', 0.2)),
    -- a title as its own neighbour
    jsonb_build_array(jsonb_build_object('movie_id', t1, 'neighbor_id', t1, 'weight', 0.1)),
    -- NaN and infinite weights
    jsonb_build_array(jsonb_build_object('movie_id', t1, 'neighbor_id', t2, 'weight', 'NaN')),
    jsonb_build_array(jsonb_build_object('movie_id', t1, 'neighbor_id', t2, 'weight', 'Infinity')),
    -- a missing weight
    jsonb_build_array(jsonb_build_object('movie_id', t1, 'neighbor_id', t2)),
    -- not an array, and an empty one
    jsonb_build_object('movie_id', t1),
    '[]'::jsonb,
    -- 21 neighbours for one title
    (select jsonb_agg(jsonb_build_object('movie_id', t1, 'neighbor_id', id, 'weight', 0.1))
     from (select id from public.movies where tmdb_id between 2 and 22) n)
  ];
begin
  foreach attempt in array attempts loop
    begin
      perform public.replace_item_neighbors('ease-top20-bad', attempt);
      raise exception 'bad load accepted: %', left(attempt::text, 120);
    exception
      when others then
        if sqlerrm like 'bad load accepted%' then raise; end if;
    end;
  end loop;
  begin
    perform public.replace_item_neighbors('ease-top20-bad', (
      select jsonb_agg(jsonb_build_object('movie_id', t1, 'neighbor_id', t2, 'weight', 0.1))
      from generate_series(1, 50001)));
    raise exception 'a 50,001-row load was accepted';
  exception when others then
    if sqlerrm not like '%above the 50,000 cap%' then raise; end if;
  end;
  begin
    perform public.replace_item_neighbors(repeat('v', 61), good);
    raise exception 'a 61-character model_version was accepted';
  exception when check_violation then null;
  end;
  if (select count(*) from public.item_neighbors) <> 12
     or exists (select 1 from public.item_neighbors where model_version <> 'ease-top20-test-1') then
    raise exception 'a failed load changed item_neighbors';
  end if;
end $$;

-- A second load replaces the first. It keeps 5's negative weight to 15.
do $$
declare
  loaded integer;
begin
  loaded := public.replace_item_neighbors('ease-top20-test-2', (
    select jsonb_agg(jsonb_build_object('movie_id', a.id, 'neighbor_id', b.id, 'weight', l.weight))
    from neighbor_load l
    join public.movies a on a.tmdb_id = l.movie
    join public.movies b on b.tmdb_id = l.neighbor
    where l.movie in (1, 5)));
  if loaded <> 5 or (select count(*) from public.item_neighbors) <> 5
     or exists (select 1 from public.item_neighbors where model_version <> 'ease-top20-test-2') then
    raise exception 'the second load did not replace the first';
  end if;
end $$;

-- fans_also_liked returns positive neighbours, strongest first, clamped to 1..20.
set role anon;
do $$
declare
  t1 uuid := (select id from public.movies where tmdb_id = 1);
  got text;
begin
  select string_agg(f.title, ', ' order by ord) into got
  from public.fans_also_liked(t1) with ordinality as f(id, title, genres, vote_average, poster_path, ord);
  if got <> 'Title 7, Title 2, Title 10, Title 11' then raise exception 'fans_also_liked: %', got; end if;
  if (select count(*) from public.fans_also_liked(t1, 0)) <> 1 then raise exception 'match_count 0 not clamped to 1'; end if;
  if (select count(*) from public.fans_also_liked(t1, 2)) <> 2 then raise exception 'match_count 2 not applied'; end if;
  if exists (select 1 from public.fans_also_liked((select id from public.movies where tmdb_id = 2))) then
    raise exception 'a title with no stored neighbours got some';
  end if;
  if exists (select 1 from public.fans_also_liked((select id from public.movies where tmdb_id = 5))) then
    raise exception 'fans_also_liked returned a negative neighbour';
  end if;
  begin
    perform 1 from public.item_neighbors;
    raise exception 'anon read item_neighbors';
  exception when insufficient_privilege then null;
  end;
end $$;
reset role;

-- The history is capped at 50 titles. User c liked titles 2001 to 2051, 2001
-- most recently, so 2051 is the 51st and its neighbour 2100 is not scored,
-- while 2050's neighbour 2101 is.
insert into auth.users (id, email) values ('00000000-0000-0000-0000-0000000000c3', 'c@example.com');
insert into public.movies (tmdb_id, media_type, title, genres)
select g, 'movie', 'Title ' || g, array['Drama'] from generate_series(2001, 2051) g
union all select g, 'movie', 'Title ' || g, array['Drama'] from generate_series(2100, 2101) g;
set role service_role;
do $$
declare
  c uuid := '00000000-0000-0000-0000-0000000000c3';
  got text;
begin
  insert into public.interactions (user_id, movie_id, type, created_at)
  select c, m.id, 'like', now() - ((m.tmdb_id - 2000) || ' minutes')::interval
  from public.movies m where m.tmdb_id between 2001 and 2051;
  perform public.replace_item_neighbors('ease-top20-cap', (
    select jsonb_agg(jsonb_build_object('movie_id', a.id, 'neighbor_id', b.id, 'weight', l.weight))
    from (values (2051, 2100, 0.5), (2050, 2101, 0.4)) as l(movie, neighbor, weight)
    join public.movies a on a.tmdb_id = l.movie
    join public.movies b on b.tmdb_id = l.neighbor));
  select string_agg(title, ', ') into got from public.match_movies_by_neighbors(c);
  if got is distinct from 'Title 2101' then raise exception 'history cap: got %', got; end if;
end $$;
reset role;

-- Supabase loads pg-safeupdate for API requests, which rejects a DELETE or
-- UPDATE with no WHERE clause, including one inside a function. This Postgres
-- does not load it, so check the function bodies instead.
do $$
declare
  unsafe text;
begin
  select string_agg(p.proname, ', ' order by p.proname) into unsafe
  from pg_proc p
  join pg_namespace n on n.oid = p.pronamespace
  where n.nspname = 'public'
    and (p.prosrc ~* '\mdelete\s+from\s+[[:alnum:]_.]+(\s+(as\s+)?[[:alnum:]_]+)?\s*(;|\mreturning\M|$)'
      or p.prosrc ~* '\mupdate\s+[[:alnum:]_.]+(\s+(as\s+)?[[:alnum:]_]+)?\s+set\s+((?!\mwhere\M)[^;])*;');
  if unsafe is not null then
    raise exception 'DELETE or UPDATE with no WHERE clause, which Supabase rejects, in: %', unsafe;
  end if;
end $$;

-- Only the service role writes interactions and ratings, and only
-- handle_new_user writes users. Before 0022 a permissive cap policy let anon
-- insert interactions for any existing user, and a signed-in user could claim
-- another person's email_hash. Column grants count too.
do $$
declare
  client text;
  tbl text;
  priv text;
begin
  foreach client in array array['anon', 'authenticated'] loop
    foreach tbl in array array['public.interactions', 'public.ratings'] loop
      foreach priv in array array['insert', 'update', 'delete', 'truncate'] loop
        if has_table_privilege(client, tbl, priv)
           or (priv in ('insert', 'update') and has_any_column_privilege(client, tbl, priv)) then
          raise exception '% can % on %', client, priv, tbl;
        end if;
      end loop;
    end loop;
    if not has_table_privilege(client, 'public.interactions', 'select') then
      raise exception '% lost select on public.interactions', client;
    end if;
    if has_any_column_privilege(client, 'public.users', 'insert')
       or has_any_column_privilege(client, 'public.users', 'update') then
      raise exception '% can write public.users', client;
    end if;
  end loop;
  foreach tbl in array array['public.interactions', 'public.ratings'] loop
    foreach priv in array array['select', 'insert', 'update', 'delete'] loop
      if not has_table_privilege('service_role', tbl, priv) then
        raise exception 'service_role lost % on %', priv, tbl;
      end if;
    end loop;
  end loop;
  if exists (select 1 from pg_policies where schemaname = 'public' and tablename = 'interactions' and policyname = 'interactions_insert_cap') then
    raise exception 'interactions_insert_cap still exists';
  end if;
end $$;

-- The same two writes as a client would send them. The WHERE uses a literal
-- ID: this stub grants no usage on schema auth, so auth.uid() would raise the
-- same insufficient_privilege the block expects.
set role anon;
do $$
begin
  insert into public.interactions (user_id, movie_id, type)
  select '00000000-0000-0000-0000-0000000000b2', id, 'like' from public.movies limit 1;
  raise exception 'anon inserted a like for another user';
exception when insufficient_privilege then null;
end $$;
set role authenticated;
do $$ begin perform set_config('request.jwt.claim.sub', '00000000-0000-0000-0000-0000000000b2', false); end $$;
do $$
begin
  update public.users set email_hash = repeat('0', 64) where id = '00000000-0000-0000-0000-0000000000b2';
  raise exception 'a signed-in user changed its email_hash';
exception when insufficient_privilege then null;
end $$;
do $$ begin perform set_config('request.jwt.claim.sub', '', false); end $$;
reset role;

-- Clients read movie_ratings, alongside movies, and only the service role
-- writes it.
do $$
declare
  client text;
  priv text;
begin
  foreach client in array array['anon', 'authenticated'] loop
    if not has_table_privilege(client, 'public.movie_ratings', 'select') then
      raise exception '% cannot read public.movie_ratings', client;
    end if;
    foreach priv in array array['insert', 'update', 'delete', 'truncate'] loop
      if has_table_privilege(client, 'public.movie_ratings', priv)
         or (priv in ('insert', 'update') and has_any_column_privilege(client, 'public.movie_ratings', priv)) then
        raise exception '% can % on public.movie_ratings', client, priv;
      end if;
    end loop;
  end loop;
  foreach priv in array array['select', 'insert', 'update', 'delete'] loop
    if not has_table_privilege('service_role', 'public.movie_ratings', priv) then
      raise exception 'service_role lost % on public.movie_ratings', priv;
    end if;
  end loop;
end $$;

-- An anon read sees a stored score, out-of-range scores are refused, and a
-- deleted title takes its row with it.
do $$
declare
  rated uuid;
  seen numeric;
begin
  insert into public.movies (tmdb_id, media_type, title, genres)
  values (990001, 'movie', 'Rated Title', '{}') returning id into rated;
  insert into public.movie_ratings (movie_id, imdb_rating, rt_rating) values (rated, 8.8, 87);

  set local role anon;
  select imdb_rating into seen from public.movie_ratings where movie_id = rated;
  reset role;
  if seen is distinct from 8.8 then
    raise exception 'anon read imdb_rating % instead of 8.8', seen;
  end if;

  begin
    update public.movie_ratings set imdb_rating = 10.5 where movie_id = rated;
    raise exception 'imdb_rating accepted 10.5';
  exception when check_violation then null;
  end;
  begin
    update public.movie_ratings set rt_rating = 101 where movie_id = rated;
    raise exception 'rt_rating accepted 101';
  exception when check_violation then null;
  end;
  begin
    update public.movie_ratings set checked_at = null where movie_id = rated;
    raise exception 'checked_at accepted null';
  exception when not_null_violation then null;
  end;

  delete from public.movies where id = rated;
  if exists (select 1 from public.movie_ratings where movie_id = rated) then
    raise exception 'deleting a title left its movie_ratings row';
  end if;
end $$;
