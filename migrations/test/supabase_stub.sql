-- The parts of a Supabase database the migrations depend on, so they can run
-- against plain Postgres with pgvector: the API roles, the auth schema and
-- auth.uid(), and the extensions schema. Default privileges mirror Supabase,
-- where new tables and functions are granted to all three roles.

create extension if not exists vector;
create schema if not exists extensions;
create schema if not exists auth;

do $$ begin create role anon nologin; exception when duplicate_object then null; end $$;
do $$ begin create role authenticated nologin; exception when duplicate_object then null; end $$;
do $$ begin create role service_role nologin bypassrls; exception when duplicate_object then null; end $$;

create table if not exists auth.users (
  id uuid primary key,
  email text,
  is_anonymous boolean default false,
  created_at timestamptz default now(),
  last_sign_in_at timestamptz,
  raw_user_meta_data jsonb default '{}'
);

create or replace function auth.uid() returns uuid language sql stable as $$
  select nullif(current_setting('request.jwt.claim.sub', true), '')::uuid
$$;

grant usage on schema public, extensions to anon, authenticated, service_role;
alter default privileges in schema public grant all on tables to anon, authenticated, service_role;
alter default privileges in schema public grant all on functions to anon, authenticated, service_role;
