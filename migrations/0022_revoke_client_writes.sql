-- No client needs to write these tables. The API writes interactions and
-- ratings with the service role, and handle_new_user creates each users row.
--
-- interactions_insert_cap was PERMISSIVE, so Postgres ORed it with
-- interactions_insert_own: any caller with fewer than 500 rows of its own,
-- including anon with no session, could insert interactions for any existing
-- user. It capped nothing either, since insert_own alone allows unlimited own
-- rows.
--
-- users_update_own let a signed-in user, guests included, set its own
-- email_hash to someone else's. That person's sign-up would then fail on
-- users_email_hash_key inside handle_new_user.

revoke insert, update, delete, truncate on public.interactions, public.ratings from anon, authenticated;
revoke insert, update on public.users from anon, authenticated;

drop policy if exists interactions_insert_cap on public.interactions;
