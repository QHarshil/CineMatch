# Tracking plan

Events the frontend sends to the Worker's `POST /events`. The metrics built from them, and their definitions, are on [/product](https://cinematch.harshilc.com/product); the queries are in `edge/src/metrics.ts`. Privacy rules are in `edge/README.md` under Product events.

Every event also records the visitor-day hash, country, device class (mobile or desktop), whether the visitor is signed in, and a bot reason. The first beacon after a page load carries the referring host when it is another site, and the Worker stores it on that beacon's views.

| Event | Sent when | `surface` | `detail` | `position` | `count` |
|---|---|---|---|---|---|
| `view` | the route changes | route, IDs as `[id]` | | | |
| `open` | a title card, search suggestion or assistant pick is clicked | the list, below | | index in the list | |
| `search` | search results arrive | `browse`, `search-bar:inline`, `search-bar:hero`, `search-bar:header` | retrieval mode on `browse` | | results |
| `like`, `dislike`, `watch`, `skip` | an interaction is added, not removed | `title`, `assistant` (like and dislike only) | | | |
| `rate` | a rating is saved | `title` | | | score, 1 to 10; 7 or more counts as a discovery |
| `assistant` | an assistant run finishes | | run status | | picks shown |
| `signin_start` | a magic link is sent | | `email` | | |
| `signin_done` | a magic link lands, or guest sign-in succeeds | | `email`, `guest` | | |

`save`, `dismiss`, `mood` and `taste_pick` are accepted by the Worker for the taste-profile home and not sent yet.

## Surfaces for `open`

| Surface | List |
|---|---|
| `home:trending`, `home:top-rated`, `home:new` | home page rows |
| `title:similar`, `title:fans` | title page rows |
| `for-you:top-picks`, `for-you:because`, `for-you:popular` | For You rows |
| `for-you:demo` | demo profiles shown to signed-out visitors |
| `browse:search`, `browse:catalog` | browse grid, with and without a query |
| `search-bar` | search suggestions |
| `assistant` | assistant picks |

## Adding an event

1. Add the name to `EVENT_NAMES` in `edge/src/events.ts` and `ProductEventName` in `frontend/src/lib/telemetry.ts`. Deploy the Worker first; it drops names it does not know.
2. Keep `surface` within `[a-z0-9/[\]_:-]`, 48 characters, and `detail` within `[a-z0-9_-]`, 32 characters. Values outside are stored as empty.
3. Never send a title, query text, or anything typed by the visitor.
