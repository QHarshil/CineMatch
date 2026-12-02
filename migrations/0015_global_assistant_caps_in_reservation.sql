-- The global run and token caps were checked in the backend against totals
-- read under per-network and per-user locks only, so reservations from
-- different users each saw the count before the others and all got the model.
-- The overshoot grew with concurrency. The reservation now decides model
-- access itself under one global lock. A run past a global cap is still
-- reserved and counted against its user, and answers from search.
--
-- There is also a daily time budget. Cloud Run bills a streaming run for its
-- whole duration, and its free tier is CPU time, so a slow provider could spend
-- it with few runs. A model run holds its run timeout in latency_ms until it
-- finishes, as it holds its token cap in input_tokens, and the finished run
-- overwrites both with real values.
--
-- Apply before deploying a backend that sends p_global_run_limit: an older
-- function rejects the unknown arguments. An older backend keeps working
-- against this one and ignores model_allowed.
drop function if exists public.reserve_assistant_run(uuid, uuid, text, timestamptz, integer, integer, text, text, text, text, integer, integer);

create function public.reserve_assistant_run(
  p_run_id uuid,
  p_user_id uuid,
  p_ip_hash text,
  p_since timestamptz,
  p_user_limit integer,
  p_ip_limit integer,
  p_request_id text,
  p_prompt_version text,
  p_model text,
  p_input_sha256 text,
  p_input_chars integer,
  p_token_hold integer default 0,
  p_global_run_limit integer default null,
  p_global_token_limit bigint default null,
  p_time_hold_ms integer default 0,
  p_global_ms_limit bigint default null
)
returns table (
  allowed boolean,
  reason text,
  model_allowed boolean,
  user_runs bigint,
  ip_runs bigint,
  total_runs bigint,
  total_tokens bigint,
  total_ms bigint
)
language plpgsql
security definer
set search_path = ''
as $$
declare
  u bigint;
  n bigint;
  t bigint;
  tok bigint;
  ms bigint;
  hold integer := greatest(coalesce(p_token_hold, 0), 0);
  time_hold integer := greatest(coalesce(p_time_hold_ms, 0), 0);
  model_ok boolean;
begin
  -- Network, then user, then global, so two reservations cannot deadlock.
  -- The global lock makes the cap check and the insert atomic across users.
  perform pg_advisory_xact_lock(hashtextextended('assistant-ip:' || p_ip_hash, 0));
  perform pg_advisory_xact_lock(hashtextextended('assistant-user:' || p_user_id::text, 0));
  perform pg_advisory_xact_lock(hashtextextended('assistant-global', 0));

  select
    count(*) filter (where r.user_id = p_user_id),
    count(*) filter (where r.ip_hash = p_ip_hash),
    count(*),
    coalesce(sum(r.input_tokens + r.output_tokens), 0),
    coalesce(sum(r.latency_ms), 0)
  into u, n, t, tok, ms
  from public.assistant_runs r
  where r.created_at >= p_since;

  if u >= p_user_limit then
    return query select false, 'user'::text, false, u, n, t, tok, ms;
    return;
  end if;
  if n >= p_ip_limit then
    return query select false, 'network'::text, false, u, n, t, tok, ms;
    return;
  end if;

  -- A run may call the model only if a full hold still fits under every cap.
  model_ok := (p_global_run_limit is null or t < p_global_run_limit)
          and (p_global_token_limit is null or tok + hold <= p_global_token_limit)
          and (p_global_ms_limit is null or ms + time_hold <= p_global_ms_limit);

  insert into public.assistant_runs
    (id, user_id, request_id, prompt_version, model, status, input_sha256, input_chars, ip_hash, latency_ms, input_tokens)
  values
    (p_run_id, p_user_id, p_request_id, p_prompt_version, p_model, 'running', p_input_sha256, p_input_chars, p_ip_hash,
     case when model_ok then time_hold else 0 end,
     case when model_ok then hold else 0 end);

  return query select true, null::text, model_ok, u, n, t, tok, ms;
end;
$$;

revoke execute on function public.reserve_assistant_run from public, anon, authenticated;
grant execute on function public.reserve_assistant_run to service_role;

-- The usage endpoint reports the same totals, so model_available agrees with
-- the reservation.
drop function if exists public.assistant_usage(uuid, text, timestamptz);

create function public.assistant_usage(p_user_id uuid, p_ip_hash text, p_since timestamptz)
returns table (user_runs bigint, ip_runs bigint, total_runs bigint, total_tokens bigint, total_ms bigint)
language sql
stable
security definer
set search_path = ''
as $$
  select
    count(*) filter (where r.user_id = p_user_id),
    count(*) filter (where r.ip_hash = p_ip_hash),
    count(*),
    coalesce(sum(r.input_tokens + r.output_tokens), 0),
    coalesce(sum(r.latency_ms), 0)
  from public.assistant_runs r
  where r.created_at >= p_since;
$$;

revoke execute on function public.assistant_usage from public, anon, authenticated;
grant execute on function public.assistant_usage to service_role;
