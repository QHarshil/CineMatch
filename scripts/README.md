# CineMatch Scripts

Data pipeline scripts for populating and maintaining the movie database.

## seed_movies.go

Populates the Supabase `movies` table with TMDB data (movies and/or TV shows) and Gemini embeddings. Builds the initial catalog, ingests new releases in `recent` mode, and re-embeds the existing catalog in `--reembed` mode. A run that writes vectors ends by recomputing each title's stored similar titles; `--refresh-similar` does only that.

```bash
cd scripts
go run . --media both --count 700                # initial catalog: 700 movies + 700 shows
go run . --media movie                           # movies only (default)
go run . --media both --mode recent --count 100  # newest releases (freshness cron)
go run . --dry-run                               # fetch + embed, skip the DB write
go run . --reembed --dry-run                     # count rows not yet on EMBED_MODEL
go run . --reembed                               # re-embed them in place
go run . --refresh-similar                       # recompute stored similar titles only
go run . --ratings                               # store OMDb scores, up to 900 titles
```

Flags: `--media` (`movie` | `tv` | `both`), `--mode` (`popular` | `recent`), `--count` (titles per media type, split across languages, default 500), `--languages` (comma-separated TMDB original-language codes, default `en,ko`), `--dry-run`, `--reembed`, `--refresh-similar`, `--ratings`. The program spans several files, so run it with `go run .`.

**Prerequisite:** apply the migrations in `migrations/` first: `0002_add_media_type.sql` (the `media_type` column + `(tmdb_id, media_type)` unique index, since TMDB movie and TV IDs are separate namespaces), `0003_add_original_language.sql` (stores `original_language` for the language filter), `0016_embedding_model.sql` (the `embedding_model` column every write sets), and `0020_title_similarities.sql` (the table and refresh function for similar titles).

**What it does:**
1. Fetches titles from TMDB discover (`/discover/movie` and/or `/discover/tv`), 20 per page, sorted by popularity or release date
2. Maps TMDB genre IDs to names using `/genre/movie/list` and `/genre/tv/list`
3. Embeds `title. overview` with `gemini-embedding-001` through `batchEmbedContents`: `RETRIEVAL_DOCUMENT`, 1536 dimensions, L2-normalized, up to 100 texts per call
4. Upserts into Supabase in batches of 50, deduplicated by `(tmdb_id, media_type)`, with `embedding_model` set on every embedded row
5. If any title got a new vector, recomputes every title's stored similar titles (see below)

**Rate limits.** The Gemini key comes from a Google Cloud project with no billing account. Its free tier for `gemini-embedding-001` is 100 requests a minute, 30,000 tokens a minute and 1,000 requests a day, as AI Studio's rate-limit page shows them (the public docs list no free-tier figures for this model). The daily count resets at midnight Pacific. The seeder assumes each text in a batch counts as one request, so it sends one batch of at most 100 texts and about 20,000 estimated tokens every 65 seconds, and makes no retries. That embeds about 1,000 titles in 11 minutes, which is a full day's quota. TMDB requests are 260ms apart (under 40 per 10 seconds).

**When the quota runs out.** A 429, or any other failed batch, stops embedding. Titles embedded before it are saved with their vectors. The rest are saved without the embedding columns, so a title already in the catalog keeps its old vector and a new title has none until `--reembed` fills it in. Keyword and title search still find a row without a vector; vector search, similar titles and recommendations skip it.

**Required env vars:** `SUPABASE_URL`, `SUPABASE_SECRET_KEY`, `GEMINI_API_KEY` (not needed with `--refresh-similar` or `--ratings`), `TMDB_READ_ACCESS_TOKEN` (only for a seed), `OMDB_API_KEY` (only with `--ratings`). `EMBED_MODEL` (default `gemini-embedding-001`) must match the model the API embeds queries with.

### Re-embedding the catalog (`--reembed`)

Re-embeds, in place, every `movies` row whose `embedding_model` is not `EMBED_MODEL`, including rows from before `0016` (null). It works through the catalog 100 rows at a time in `id` order and saves each row with its model as soon as its batch returns, so a run stopped by Ctrl-C, a 429 or a crash can be started again. Finished rows are skipped. It logs progress after each batch.

When no row is left, it rebuilds every stored taste vector by calling `refresh_user_embedding` for each user in `user_embeddings`. A taste vector averages catalog vectors, so without this step it would stay in the old model's space until the user's next like. It then recomputes the stored similar titles.

`--dry-run` counts the rows and taste vectors and prints the minimum run time and the number of free-tier days it needs, without embedding or writing anything.

About 2,000 titles take two free-tier days: about 11 minutes of run time on each, 1,000 titles a day. If Google counts a batch as one request, the whole run finishes in about 22 minutes on the first day. Run it before midnight Pacific and again after, or once a day until it reports `catalog re-embedded`.

### Stored similar titles (`--refresh-similar`)

Title pages read each title's 20 nearest neighbours from `title_similarities` through the `similar_titles` RPC, so a page render never scans the vector index. The neighbours depend on every title's vector, so the seeder and the re-embed recompute all of them after writing vectors. `refresh_title_similarities` takes 10 titles per call in `id` order, well inside PostgREST's 8 s statement limit; the 2,060-title catalog took 206 calls and 36 s on 2026-12-05.

After applying `0020`, run `go run . --refresh-similar` before `0021`, which points `similar_titles` at the table; pages built in between would get an empty row. Run it again if a seed or re-embed stops during this step.

### IMDb and Rotten Tomatoes scores (`--ratings`)

Title pages render each title's IMDb and Rotten Tomatoes scores from `movie_ratings` (migration `0023`) at build time, so no page view calls OMDb. `--ratings` looks up titles never checked, most popular first, then titles checked over 25 days ago, oldest first, by title, release year and type. It saves each answer as it arrives, including a title OMDb has no scores for, which waits 25 days like the rest. A run makes at most 900 lookups, under the free key's 1,000 a day, and stops cleanly when OMDb reports the daily limit. A failed lookup is skipped and retried on the next run. The run fails when OMDb rejects the key, five lookups in a row fail, every lookup fails, a write to Supabase fails, or the quota is already spent when it starts. At 900 lookups a month, each title in a catalog of about 2,000 is refreshed every two to three months.

## Monthly freshness (.github/workflows/refresh-catalog.yml)

A scheduled GitHub Actions workflow runs the seeder in `recent` mode **monthly** (English + Korean) to ingest new releases (upserts, so no duplicates). It then runs `--ratings`. Add `TMDB_READ_ACCESS_TOKEN`, `GEMINI_API_KEY`, `OMDB_API_KEY`, `SUPABASE_URL` and `SUPABASE_SECRET_KEY` as repository secrets (Settings > Secrets and variables > Actions), then it runs automatically or on demand via "Run workflow" in the Actions tab.

## backfill_details.ts

Fills `runtime`, `original_language`, and `backdrop_path` from the TMDB movie and TV detail endpoints for rows missing any of them. TMDB discover results have no runtime, so the seeder cannot set it. The refresh workflow runs this right after seeding.

```bash
cd scripts
npm ci
node backfill_details.ts            # Node 24+ runs TypeScript directly
node backfill_details.ts --dry-run  # fetch from TMDB, skip the writes
npm run typecheck && npm test
```

Only empty fields are written, so stored values are never overwritten. Requests are spaced 260ms apart across 4 workers (under TMDB's 40 per 10 seconds).

**Required env vars:** `TMDB_READ_ACCESS_TOKEN`, `SUPABASE_URL`, `SUPABASE_SECRET_KEY`
