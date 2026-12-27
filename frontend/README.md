# CineMatch Frontend

Next.js app for movie and TV browsing, search, and recommendations. Server
components render content pages (SSR for SEO and first paint); client components
handle auth, interactions, search, and the recommendation feed.

## Running locally

```bash
cd frontend
npm install
npm run dev
# http://localhost:3000
```

Build and run production:

```bash
npm run build
npm start
```

Lint, type-check, and test:

```bash
npm run lint
npm run format:check
npx tsc --noEmit
npm test          # Vitest + Testing Library render tests
```

## Environment variables

Create `frontend/.env.local` from the example:

```bash
cp .env.local.example .env.local
```

| Variable | Description |
|----------|-------------|
| `NEXT_PUBLIC_SUPABASE_URL` | Supabase project URL (e.g. `https://xyz.supabase.co`) |
| `NEXT_PUBLIC_SUPABASE_ANON_KEY` | Supabase publishable anon key (RLS restricts what it can access) |
| `NEXT_PUBLIC_API_URL` | Go backend URL (default `http://localhost:8080`) |
| `NEXT_PUBLIC_TURNSTILE_SITE_KEY` | Cloudflare Turnstile site key. When set, guest and magic-link sign-in fetch a token Supabase Auth verifies; unset in local dev skips the widget |

Only `NEXT_PUBLIC_*` vars reach the browser. The Supabase service key and
Gemini key are read by the Go backend and `scripts/`; the TMDB token and OMDb
key only by `scripts/`.

## Pages

| Route | Rendering | Description |
|-------|-----------|-------------|
| `/` | ISR (1 h) + client | Taste picker: choose up to five of 12 well-rated films and series. The page names the genres and era they share and recommends nearby titles, each labeled with the pick it came from. Neighbor lists ship with the page, and picks and saves stay in localStorage, so picking makes no API call. Below: a live `/discover` terminal, a scroll story of one agent run, measured eval results, and the production grid |
| `/assistant` | static + client | The grounded assistant: streamed tool steps, pick cards with a confidence meter and like/dislike, answer chips when it asks a question, a "What I know" panel of learned preferences, and a sticky agent trace with the audit run ID. Guest sign-in for visitors, behind Turnstile when a site key is set |
| `/browse` | ISR (1 h) + client | Genre chips, sort dropdown (popular/top-rated/newest/A-Z), 30-per-page pagination. The first page is prerendered |
| `/browse?q=term` | client | Natural-language results from `/discover` (hybrid retrieval), labeled with how they matched |
| `/movie/[id]` | SSG | Detail: TMDB backdrop, poster, ratings, genres, overview, interaction buttons, similar titles, fans also liked. Every title is prerendered at deploy and never regenerated, and an unknown ID gets the static 404, so new titles and catalog changes appear after the next deploy. A failed catalog read fails the page, which the build retries three times |
| `/for-you` | static + client | Personalized recommendations (auth required): "Top Picks" with the nearest liked title and ranker factors under each, "Because you liked X", and popular rows. Signed-out visitors get demo taste profiles |
| `/how-it-works` | ISR (1 h) + client | Technical deep-dive: pipeline diagram, live pgvector similarity demo, ranker eval, the AI layer with retrieval and agent eval tables, tech stack |
| `/product` | ISR (30 min) | How CineMatch is doing: the weekly-discoveries north star, its inputs, a 28-day trend, where opened titles came from, metric definitions, and how visits are counted, with an opt-out. Reads the Worker's hourly `/metrics` snapshot |
| `/search?q=term` | redirect | `next.config.ts` redirects to `/browse?q=term` |
| `/login` | static + client | Supabase magic-link sign-in, 60-second resend cooldown, Turnstile check when a site key is set |
| `/auth/callback` | route handler | Exchanges the magic-link code for a session and lands on `?next=` with `#signed-in`, which the page counts and removes; the only route that runs per request |

Prerendered pages read the catalog through a cookie-free Supabase client
(`src/lib/supabase-public.ts`) and never call the Go API at build or render
time. Calls to the API run in the browser. The browser Supabase client loads
only for visitors with a session cookie or who start signing in
(`src/lib/supabase-loader.ts`).

Movie cards and the detail page show a Film/TV badge from each title's
`media_type`.

## Design

A dark editorial look: near-black canvas, slightly lighter section washes,
hairline-grid framing, Fraunces and Newsreader serifs, periwinkle for actions,
and JetBrains Mono for data and terminals. Tokens live in `src/app/globals.css`
(Tailwind v4 `@theme`), on top of shadcn/ui (Base UI) primitives and Lucide
icons.

## Motion

Motion runs only under `(prefers-reduced-motion: no-preference)`. Markup
renders complete first, so content reads the same with JavaScript off. Only the
landing page uses Lenis and GSAP. `src/lib/motion-loader.ts` imports them after
the load event, once the main thread is idle, so the page's own scripts and
images download first. Headings, counters and bars already on screen or
scrolled past at that point skip their entrance. Above-the-fold headlines use
the CSS `rise-in` entrance, which animates only their offset, so the text
counts toward LCP at first paint.

- **Lenis** (`smooth-scroll.tsx`) smooths page scroll on GSAP's ticker, so
  ScrollTrigger reads the position Lenis renders. Nested scroll areas opt out
  with `data-lenis-prevent`.
- **GSAP**: `SplitHeading` (SplitText line reveal), `CountUp`, and the pinned
  assistant story on the landing page.
- **React Bits**: `SplitHeading` and `SpotlightCard` are adapted from React
  Bits. The spotlight writes pointer position to CSS variables, so the mouse
  never triggers a re-render.

## Assistant client

`src/lib/assistant-stream.ts` is a dependency-free, typed parser for the
`/assistant` event stream. It validates each event's shape and ignores unknown
ones. The eval runner in `eval/ai` imports the same file.
`src/lib/assistant-session.ts` folds events into UI state as a pure reducer,
and `src/hooks/use-assistant.ts` owns the stream, cancellation, and quota. It
also creates a random `conversation_id` per chat, replaced on New chat, which
scopes the preferences the assistant keeps for that chat. A `clarify` event
renders its options as answer chips; a chip sends its label as the next
message.

The "What I know" panel (`src/app/assistant/known-preferences.tsx`) lists the
preferences the assistant learned, in two groups: this chat and saved.
`src/hooks/use-known-preferences.ts` reads `preference_facets` from Supabase
under RLS, applies `preference` events on top while a run streams, and sends
deletes and keeps to `POST /assistant/preferences/forget` and `/keep`. Labels
for rows read from Supabase come from `src/lib/preferences.ts`, which must
match `facetLabel` in `backend/assistant/preferences.go`. If the read fails,
for example before migration 0017 is applied, the panel stays hidden.

## Product events

`src/lib/telemetry.ts` queues events in memory and sends them as one
`text/plain` beacon to the Worker's `/events` when the page is hidden, after
15 seconds without a new event, or at 20 events. No cookies and no storage,
except the opt-out flag. No beacon is sent when the browser sends Global
Privacy Control or Do Not Track, or after "Stop counting me" on `/product`.
Interaction and rating writes then carry `X-No-Count: 1`, and the Worker skips
them (`src/lib/counting.ts`).
`src/components/page-view-tracker.tsx` counts a view per route, with IDs
replaced by `[id]`. Lists pass a `surface` such as `title:similar` to
`MovieCard`, so an open records where it came from and at which position. The
event names and fields are in `docs/product/tracking-plan.md`.

## Client-side protections

- Search is debounced to 500ms.
- Interaction buttons disable briefly after each click.
- A toast surfaces on API rate limit (429).
- The magic-link button has a 60-second cooldown.
