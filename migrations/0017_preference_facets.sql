-- Structured preferences the assistant learns in conversation. A facet is one
-- (facet, value) pair from a fixed vocabulary, or one catalog title, with a
-- polarity and a strength. There is no free-text column, so nothing a model or
-- a catalog overview writes here can come back as an instruction.
--
-- Session facets belong to one conversation and expire after 24 hours.
-- Persistent facets are saved for later conversations; an inferred facet can
-- never be persistent. A change of mind writes a new row and marks the old one
-- superseded, so corrections stay visible for 30 days.
--
-- Facets do not feed the taste vector: refresh_user_embedding still reads only
-- interactions.

create table public.preference_vocab (
  facet text not null check (facet in ('genre', 'language', 'era', 'runtime', 'rating_floor', 'media_type')),
  value text not null check (char_length(value) between 1 and 40),
  primary key (facet, value)
);

-- Genre values are the canonical words resolveGenres accepts
-- (backend/assistant/genres.go). Runtime and rating floors are upper and lower
-- bounds, so they only take the prefer polarity.
insert into public.preference_vocab (facet, value)
select 'genre', v from unnest(array[
  'action', 'adventure', 'animation', 'comedy', 'crime', 'documentary', 'drama', 'family',
  'fantasy', 'science fiction', 'history', 'horror', 'music', 'mystery', 'romance', 'thriller',
  'war', 'western', 'kids', 'politics', 'reality', 'talk', 'news', 'soap'
]) v
union all
select 'language', v from unnest(array[
  'en', 'ko', 'ja', 'es', 'fr', 'it', 'zh', 'hi', 'pt', 'de', 'ru', 'sv', 'no', 'da'
]) v
union all
select 'era', v from unnest(array[
  'pre1970', '1970s', '1980s', '1990s', '2000s', '2010s', '2020s'
]) v
union all
select 'runtime', v from unnest(array['le90', 'le120', 'le150']) v
union all
select 'rating_floor', v from unnest(array['6', '7', '8']) v
union all
select 'media_type', v from unnest(array['movie', 'tv']) v;

alter table public.preference_vocab enable row level security;

create policy preference_vocab_select_all on public.preference_vocab
  for select using (true);

revoke insert, update, delete, truncate on public.preference_vocab from anon, authenticated;

create table public.preference_facets (
  id uuid primary key default gen_random_uuid(),
  user_id uuid not null references public.users (id) on delete cascade,
  scope text not null check (scope in ('persistent', 'session')),
  conversation_id uuid,
  facet text not null check (facet in ('genre', 'language', 'era', 'runtime', 'rating_floor', 'media_type', 'title')),
  value text,
  movie_id uuid references public.movies (id) on delete cascade,
  polarity text not null check (polarity in ('prefer', 'avoid')),
  strength text not null check (strength in ('mild', 'strong', 'must')),
  confidence real not null default 1 check (confidence >= 0 and confidence <= 1),
  source text not null check (source in ('stated', 'inferred', 'corrected')),
  run_id uuid references public.assistant_runs (id) on delete set null,
  turn_index integer check (turn_index >= 0 and turn_index < 1000),
  created_at timestamptz not null default now(),
  expires_at timestamptz,
  -- Deferred so a correction can mark the old row before inserting the new
  -- one. Deleting a row deletes the rows it replaced.
  superseded_by uuid references public.preference_facets (id) on delete cascade deferrable initially deferred,

  -- A title facet names a catalog title; every other facet takes a vocabulary
  -- value. The composite key is not checked when value is null, so title rows
  -- skip it.
  constraint preference_facets_target check (
    (facet = 'title' and movie_id is not null and value is null)
    or (facet <> 'title' and movie_id is null and value is not null)
  ),
  constraint preference_facets_vocab foreign key (facet, value) references public.preference_vocab (facet, value),
  constraint preference_facets_bounds_prefer check (polarity = 'prefer' or facet not in ('runtime', 'rating_floor')),
  constraint preference_facets_inferred_session check (not (source = 'inferred' and scope = 'persistent')),
  constraint preference_facets_scope_shape check (
    (scope = 'persistent' and conversation_id is null and expires_at is null)
    or (scope = 'session' and conversation_id is not null and expires_at is not null)
  )
);

-- One active row per key. A session key includes its conversation.
create unique index preference_facets_active_key on public.preference_facets (
  user_id, scope,
  coalesce(conversation_id, '00000000-0000-0000-0000-000000000000'::uuid),
  facet, coalesce(value, ''),
  coalesce(movie_id, '00000000-0000-0000-0000-000000000000'::uuid)
) where superseded_by is null;

create index preference_facets_user_idx on public.preference_facets (user_id) where superseded_by is null;
create index preference_facets_superseded_by_idx on public.preference_facets (superseded_by) where superseded_by is not null;
create index preference_facets_expires_idx on public.preference_facets (expires_at) where expires_at is not null;

-- People read their own facets, including history. Every write goes through
-- the functions below as service_role.
alter table public.preference_facets enable row level security;

create policy preference_facets_select_own on public.preference_facets
  for select using ((select auth.uid()) = user_id);

revoke insert, update, delete, truncate on public.preference_facets from anon, authenticated;

-- Writes one facet under a per-user lock. Returns the active row's id and one
-- of:
--   created    a new key
--   updated    an existing key changed polarity, strength or source; the old
--              row is superseded, and a stated change of polarity is stored as
--              corrected
--   unchanged  the same facet again, or an inferred write over a stated one;
--              a session row gets a fresh 24 hours
--   limit      a new key over the cap (30 saved, 20 per conversation); nothing
--              was written
create function public.upsert_preference_facet(
  p_user_id uuid,
  p_scope text,
  p_conversation_id uuid,
  p_facet text,
  p_value text,
  p_movie_id uuid,
  p_polarity text,
  p_strength text,
  p_confidence real,
  p_source text,
  p_run_id uuid default null,
  p_turn_index integer default null
)
returns table (facet_id uuid, status text)
language plpgsql
security definer
set search_path = ''
as $$
declare
  v_conversation uuid := case when p_scope = 'session' then p_conversation_id end;
  v_expires timestamptz := case when p_scope = 'session' then now() + interval '24 hours' end;
  v_old public.preference_facets%rowtype;
  v_id uuid := gen_random_uuid();
  v_source text := p_source;
  v_active integer;
begin
  perform pg_advisory_xact_lock(hashtextextended('preference-user:' || p_user_id::text, 0));

  -- Expired session rows never block a key or count toward a cap.
  delete from public.preference_facets f
  where f.user_id = p_user_id and f.scope = 'session' and f.expires_at <= now();

  select * into v_old
  from public.preference_facets f
  where f.user_id = p_user_id
    and f.scope = p_scope
    and f.conversation_id is not distinct from v_conversation
    and f.facet = p_facet
    and f.value is not distinct from p_value
    and f.movie_id is not distinct from p_movie_id
    and f.superseded_by is null
  for update;

  if found then
    if (v_old.polarity = p_polarity and v_old.strength = p_strength and v_old.source = p_source)
       or (p_source = 'inferred' and v_old.source <> 'inferred') then
      update public.preference_facets f set expires_at = v_expires where f.id = v_old.id and f.scope = 'session';
      return query select v_old.id, 'unchanged'::text;
      return;
    end if;
    if p_source = 'stated' and v_old.polarity <> p_polarity then
      v_source := 'corrected';
    end if;
    update public.preference_facets f set superseded_by = v_id where f.id = v_old.id;
  else
    select count(*) into v_active
    from public.preference_facets f
    where f.user_id = p_user_id
      and f.scope = p_scope
      and f.conversation_id is not distinct from v_conversation
      and f.superseded_by is null;
    if v_active >= (case when p_scope = 'persistent' then 30 else 20 end) then
      return query select null::uuid, 'limit'::text;
      return;
    end if;
  end if;

  insert into public.preference_facets (
    id, user_id, scope, conversation_id, facet, value, movie_id, polarity, strength,
    confidence, source, run_id, turn_index, expires_at
  ) values (
    v_id, p_user_id, p_scope, v_conversation, p_facet, p_value, p_movie_id, p_polarity, p_strength,
    coalesce(p_confidence, 1), v_source, p_run_id, p_turn_index, v_expires
  );
  return query select v_id, case when v_old.id is null then 'created' else 'updated' end;
end;
$$;

-- The facets a run starts from: every saved facet plus this conversation's
-- unexpired session facets, with the title for title facets.
create function public.active_preference_facets(p_user_id uuid, p_conversation_id uuid default null)
returns table (
  id uuid,
  scope text,
  facet text,
  value text,
  movie_id uuid,
  title text,
  polarity text,
  strength text,
  confidence real,
  source text,
  created_at timestamptz,
  expires_at timestamptz
)
language sql
stable
security definer
set search_path = ''
as $$
  select f.id, f.scope, f.facet, f.value, f.movie_id, m.title, f.polarity, f.strength,
         f.confidence, f.source, f.created_at, f.expires_at
  from public.preference_facets f
  left join public.movies m on m.id = f.movie_id
  where f.user_id = p_user_id
    and f.superseded_by is null
    and (f.scope = 'persistent'
         or (f.conversation_id = p_conversation_id and f.expires_at > now()))
  order by f.scope, f.created_at;
$$;

-- Deletes one of the person's facets and the rows it replaced.
create function public.delete_preference_facet(p_user_id uuid, p_id uuid)
returns boolean
language sql
security definer
set search_path = ''
as $$
  with removed as (
    delete from public.preference_facets f
    where f.id = p_id and f.user_id = p_user_id
    returning 1
  )
  select exists (select 1 from removed);
$$;

-- Clears saved facets ('persistent'), session facets ('session', one
-- conversation when p_conversation_id is set), or everything (null).
create function public.clear_preference_facets(p_user_id uuid, p_scope text default null, p_conversation_id uuid default null)
returns integer
language sql
security definer
set search_path = ''
as $$
  with removed as (
    delete from public.preference_facets f
    where f.user_id = p_user_id
      and (p_scope is null or f.scope = p_scope)
      and (p_conversation_id is null or f.conversation_id = p_conversation_id)
    returning 1
  )
  select count(*)::integer from removed;
$$;

-- Saves a session facet the person chose to keep. Keeping is their own
-- decision, so the saved row is stated even when the session row was
-- inferred. The session row is removed unless the saved cap was reached.
create function public.keep_preference_facet(p_user_id uuid, p_id uuid)
returns table (facet_id uuid, status text)
language plpgsql
security definer
set search_path = ''
as $$
declare
  v_row public.preference_facets%rowtype;
  v_kept record;
begin
  perform pg_advisory_xact_lock(hashtextextended('preference-user:' || p_user_id::text, 0));
  select * into v_row
  from public.preference_facets f
  where f.id = p_id and f.user_id = p_user_id and f.scope = 'session'
    and f.superseded_by is null and f.expires_at > now();
  if not found then
    return;
  end if;
  select * into v_kept
  from public.upsert_preference_facet(
    p_user_id, 'persistent', null, v_row.facet, v_row.value, v_row.movie_id,
    v_row.polarity, v_row.strength, 1, 'stated', v_row.run_id, v_row.turn_index);
  if v_kept.status <> 'limit' then
    delete from public.preference_facets f where f.id = v_row.id;
  end if;
  return query select v_kept.facet_id, v_kept.status;
end;
$$;

-- Run by the maintenance workflow: expired session rows, and history older
-- than 30 days.
create function public.purge_expired_session_facets()
returns integer
language sql
security definer
set search_path = ''
as $$
  with removed as (
    delete from public.preference_facets f
    where (f.scope = 'session' and f.expires_at <= now())
       or (f.superseded_by is not null and f.created_at < now() - interval '30 days')
    returning 1
  )
  select count(*)::integer from removed;
$$;

revoke execute on function public.upsert_preference_facet from public, anon, authenticated;
revoke execute on function public.active_preference_facets from public, anon, authenticated;
revoke execute on function public.delete_preference_facet from public, anon, authenticated;
revoke execute on function public.clear_preference_facets from public, anon, authenticated;
revoke execute on function public.keep_preference_facet from public, anon, authenticated;
revoke execute on function public.purge_expired_session_facets from public, anon, authenticated;
grant execute on function public.upsert_preference_facet to service_role;
grant execute on function public.active_preference_facets to service_role;
grant execute on function public.delete_preference_facet to service_role;
grant execute on function public.clear_preference_facets to service_role;
grant execute on function public.keep_preference_facet to service_role;
grant execute on function public.purge_expired_session_facets to service_role;

-- The clarify policy's log. Features are numbers only, so the audit row holds
-- no text from the conversation.
create function public.is_numeric_feature_map(p_features jsonb)
returns boolean
language sql
immutable
strict
set search_path = ''
as $$
  -- CASE keeps jsonb_each from seeing a non-object, which it rejects.
  select case when jsonb_typeof(p_features) = 'object' then
    (select count(*) <= 32 and coalesce(bool_and(jsonb_typeof(e.value) = 'number' and char_length(e.key) <= 40), true)
     from jsonb_each(p_features) e)
  else false end;
$$;

alter table public.assistant_runs
  add column conversation_id uuid,
  add column turn_index integer check (turn_index >= 0 and turn_index < 1000),
  add column policy_version text check (char_length(policy_version) <= 40),
  add column policy_action text check (policy_action in ('recommend', 'ask', 'slate')),
  add column policy_propensity real check (policy_propensity > 0 and policy_propensity <= 1),
  add column policy_features jsonb check (public.is_numeric_feature_map(policy_features));
