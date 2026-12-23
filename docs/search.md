# Search Integration

searchy defaults to native Go metasearch over external indexes. The existing
SearXNG aggregator is retained behind the same `search.Backend` contract for
optional fallback and explicit switchback. Search needs no separate service or
database.

## Backend selection and startup

- `SEARCH_BACKEND=native` (default): direct native sources, with
  `SEARCH_FALLBACK=searxng` (default) for bounded weak/empty-result fallback.
- `SEARCH_FALLBACK=none`: native alone, with no SearXNG requests.
- `SEARCH_BACKEND=searxng`: the existing SearXNG aggregator owns the search;
  native sources and their fallback setting are not involved.

Local Compose starts the bot and the private fallback together. Keep its
SearXNG image, settings mount and network so switchback is available. For a
native-only local run, set `SEARCH_FALLBACK=none` in `.env` and run from the
repository root:

```sh
docker compose -f deploy/docker-compose.yml up -d --build --no-deps bot
```

Compose resolves the complete manifest, so `.env` and `SEARXNG_SECRET` are still
needed even if the SearXNG service is not started. This does not stop an existing
fallback container. Direct `make run` reads exported environment variables, not
`.env`; with fallback disabled only `BOT_TOKEN` is required for search.

To switch back, set `SEARCH_BACKEND=searxng`, ensure the private SearXNG instance
is running with JSON enabled, and recreate/restart the bot so it reads the new
environment. Outside Compose, set `SEARXNG_URL` to the instance. Deployment and
image-digest rollback still follow [the existing release process](releases.md).
These local startup commands are not production deployment instructions.

## Native sources and controls

- Bing and DuckDuckGo provide direct image and video results.
- Wikimedia Commons adds images when `SAFE_SEARCH=0`. It has no equivalent
  adult-content filter, so it is excluded for moderate/strict searches.
- `SAFE_SEARCH` keeps `0` off, `1` moderate and `2` strict; adapters translate
  this policy into source-specific settings.
- Effective search language follows the saved user language or Telegram hint.
  An explicit operator `LANGUAGE` override applies to native as well as SearXNG;
  adapters translate locales into each source's parameters.
- `ENGINES_*`, `DISCOVERY_PERCENT`, `DISCOVERY_WEAK_PERCENT` and `IMAGE_PROXY`
  are SearXNG-only settings. Native uses its own source set and ranking.

Leading `i:`/`v:` prefixes narrow the categories; the last one wins. Plain
`red panda` searches both. Prefixes also work in `/search`; text inside the
query is not rewritten.

Direct adapters depend on source HTML/JSON structure, token acquisition and
upstream access policy. Markup changes, throttling and challenges can reduce or
break a source even when searchy is healthy. Use saved public response fixtures
to check parsers, and query-free source errors, timing and usable-result counts
to diagnose failures. Do not log request URLs, tokens or upstream bodies that
can contain query text.

## Incremental retrieval and stable pagination

The engine collects sources in parallel and ranks normalized, de-duplicated
results using title coverage, source position, cross-source consensus and site
and category diversity.

A page is sent as soon as it is full: `min(MAX_RESULTS, 24)` results, with an
equal share for each requested category. In practice Bing fills it alone, and
DuckDuckGo and Wikimedia join from the second page on. A page that is not full
waits for the remaining sources, but no longer than `NATIVE_FIRST_PAGE_WAIT`
once it has something useful to show. A DM/group grid has no later pages, so it
always gives slower sources that window and then stops waiting if it is full.

Once returned, an inline page is frozen. Late results enter the unreturned pool
and can be ranked there, but cannot reorder or repeat cards already returned.
Scrolling consumes that pool and, when needed, asks sources for continuation.
Source exhaustion is distinct from a transient failure.

Inline pages contain up to `min(MAX_RESULTS, 24)` results, and one search can be
scrolled through ten pages: 240 results by default. The pool is also bounded by
`CACHE_SIZE`, which counts results of all sessions together. When it is full,
the least recently used idle sessions are dropped, so a deep scroller can push
out others. At the default `4096`, about sixteen sessions scrolled to the end fit;
a session scrolled only a few pages takes much less. DM/group search obtains at
most `MAX_RESULTS` results in one grid.

## Search while the user types

Telegram clients send an inline query after every 400ms pause in typing, so a
finished query usually follows an unfinished one. With `SEARCH_AHEAD=true` the
engine asks Bing's suggestions how the typed text is likely to continue and
searches the two best completions in advance. If the user finishes one of them,
its first page is already in memory. Page and grid requests never do this, and
neither does the SearXNG backend.

- Only sources that tolerate extra traffic take part, which today means Bing.
  DuckDuckGo starts refusing after a handful of requests, so it is asked only
  once the user really makes the search.
- Guesses have their own limits: four searches and four source requests at a
  time, eight prepared results sets, one new guess every second after a
  burst of twenty. They never take a slot from a real search and are evicted
  before any search somebody made.
- A guess somebody asks for while it runs becomes an ordinary search with a full
  time budget, and sources that failed for the guess are asked again. It keeps
  its slot, so a few searches more than `SEARCH_MAX_CONCURRENT` can run then.
- Any trouble at such a source switches guessing off for five minutes.
- A newer query replaces guesses still running, and clearing the query stops
  them.
- The typed text goes to Bing, which receives the search itself anyway. It is
  not stored or logged. The `inline` log line has `ahead=true` when the page
  had been prepared.

In a simulation on 59 typing pauses in 20 synthetic English and Russian
queries, the first suggestion matched the final query 24 times and one of the
first two 32 times. How often that happens for real users shows only in the
logs.

## Concurrency and cursors

With constrained concurrency, initial requests to every eligible source take
priority over continuation requests. A useful single result can return after
the collection window while slower sources continue filling later pages.

Native `next_offset` is an opaque cursor within Telegram's 64-byte limit. It is
bound to the user, a process-local HMAC query identity, language, categories and
filters. Letter case and spacing are not part of the identity. Replaying it returns the same page. Invalid, mismatched or expired
cursors must not silently open a different search. Sessions are temporary and
expire `CACHE_TTL` after the last cursor request, on eviction or on restart. A
fresh query never reuses a session older than `CACHE_TTL`; it starts over.

Telegram receives one `answerInlineQuery` per inline request and asks for later
pages using `next_offset`. This is incremental retrieval inside the engine,
not an ability to push additions into an already-answered picker. DM/group
search obtains a bounded complete result pool for the existing numbered grid;
its paging, selection and vido behavior stay the same.

## Budgets, cache and degradation

| Setting | Default | Purpose |
|:--|:--|:--|
| `NATIVE_FIRST_PAGE_WAIT` | `800ms` | Longest wait for a page that is not full yet; a full page returns at once |
| `SEARCH_AHEAD` | `true` | Search likely completions while the user types |
| `NATIVE_TIMEOUT` | `3.5s` | Native source work budget |
| `REQUEST_TIMEOUT` | `8s` | Overall search budget including any fallback |
| `SEARCH_MAX_CONCURRENT` | `8` | Concurrent native searches and simultaneous upstream HTTP requests |
| `CACHE_TTL` | `5m` | In-memory result lifetime; a native session lives this long after its last cursor request |
| `CACHE_SIZE` | `4096` | Native retained-result budget including frozen pages; legacy cache entries |

Handler work, vido-link preparation and Telegram's own media fetch add separate
costs; the `inline` log line reports the parts searchy controls.

Fallback is optional and bounded by the remaining overall deadline. It is not
queried during healthy native search and cannot change an already-returned page.
A source failure may still leave useful partial results. Keep partial/degraded
status explicit; do not put failed or degraded output into the Telegram cache
as a healthy complete response. A page is degraded, and gets `cache_time` 1,
when a source failed and the page is short because of it: fewer results than it
has room for, or a requested category without its share. A full page is complete
whoever failed, and so is a page sent while slow sources are still running,
because their results go to later pages. A degraded search is not reused; the
next one starts over.

A source on a pause does not count as failed while another one answers for its
category: a pause lasts minutes, and all pages until then would be degraded. It
does count when every source of a requested category is paused, and when it stops
in the middle of a search, because it has more results and the next page asks
again.

A source that starts failing, or recovers, is logged once with a fixed reason
such as `timeout` or `http_403`. Routine calls are logged at debug level.

Result/session caches are bounded in RAM by size and time. Raw query text is
transient input, never retained in native sessions, analytics or logs; a
process-local HMAC identifies a search. Cancelling one waiter must not cancel
shared work needed by others. Late retrieval is short and bounded, and obsolete
work with no consumers is cancelled. Global, per-user and per-source limits
prevent slow upstreams from creating unlimited work.
Clearing the inline query, including leaving only a prefix, revokes that
owner's background-search lease without interrupting other users' shared work.

## Telegram media compatibility

Native normalization lives in `internal/search/native/media.go`, before results
reach the bot. It validates public HTTPS URLs and removes media Telegram does not
take as a photo: SVG, GIF, WebP, AVIF and PNG are never sent as
`InlineQueryResultPhoto.photo_url`. Video cards use their JPEG cover, retaining
the watch-page URL for the Open button and the existing vido download flow. Video
identity is canonicalized across native and fallback sources before page
deduplication.

Telegram downloads the photo itself when a user picks a card, and sends nothing
if that fails. Reliability therefore decides which URL is sent:

- Bing and DuckDuckGo images send Bing's preview, 474 pixels wide, with the size
  of the preview. In a sample of 60 every preview loaded, while 10 of 54 JPEG
  originals did not: dead links, refusals, lost connections, WebP under a `.jpg`
  name.
- The original goes to `MediaResult.OriginalURL` with the size its source claims,
  if it is an HTTPS JPEG with allowed sides and larger than the preview. It must
  not be sent before a `PhotoChecker` has accepted it.
- An HTTP original cannot be sent, but Bing signs its own copy of it. That copy is
  sent for pictures of up to 1.4 megapixels. Bing cuts it at 2 MiB, and a larger
  picture would arrive with a black lower part.
- A DuckDuckGo image without a Bing preview still sends its JPEG original
  unchecked, or another JPEG preview if the original's sides are not allowed.
- Wikimedia is a reliable host. It sends the original up to 5 MB and its
  1280-pixel thumb above that.

`NewPhotoChecker` (`photo_check.go`) reads a JPEG only up to its size, at most
256 KiB, and accepts what Telegram documents for a photo URL: status 200, declared
as `image/jpeg`, a JPEG by its bytes, at most 5 MB, sides of at most 10000 pixels
together and 20 to 1. A file that does not announce its length passes only if it
ends within those 256 KiB. Baseline, progressive, grey and CMYK files pass;
lossless, arithmetic-coded and 12-bit ones do not. It follows up to three HTTPS
redirects and sends no cookies. The addresses come from the open web, so its HTTP
client must refuse to connect to private networks; the checker looks only at the
form of a URL.

An accepted original replaces the preview only if it is larger and has the
announced shape: some sites answer with a pixel or a "no hotlinking" picture and
status 200. The preview still identifies the picture afterwards, so the same one
from another source is recognized. A refused address does not come back with
another source's result.

`TileURL` is a lighter copy of the thumb for picker tiles: 320 pixels wide from
Bing, 330 from Wikimedia, `mqdefault` for 16:9 YouTube covers. It is empty where
no lighter copy is certain to exist.

Bing serves the thumbs of pictures it marks as explicit from
`*.explicit.bing.net`, sometimes even for moderate searches. Native sources keep
them only with `SAFE_SEARCH=0`. The SearXNG fallback does not know that setting
and always drops them; otherwise it uses the same normalization. The mark is part
of an address that may be rewritten or dropped, so the parsers copy it to
`MediaResult.Explicit`.

The laboratory HTML server in `searchy-lab` fetches, decodes, resizes and
re-encodes thumbnails as JPEG through its local `/media/` endpoint. A browser can
also display formats that Telegram's inline-photo API does not accept. Neither
a working HTML preview nor a `.jpg` suffix proves Telegram can fetch and send
the actual bytes. Production does not copy the lab media proxy:
Telegram fetches the selected public photo/cover URL directly. Check real card
selection and delivery in Telegram before release.

One malformed inline media/button URL can reject the whole answer, so strict
HTTPS validation remains mandatory. Any server-side media downloading must
reject private addresses and unsafe redirects and enforce size limits. Keep
SearXNG's proxy disabled while that instance is private.

## SearXNG fallback and explicit switchback

The following engine pools, discovery quotas, ranking weights and locale fallback
apply only to the legacy SearXNG path. They do not configure native sources.

### Instance requirements

The bundled configuration enables JSON, keeps the instance internal, disables
the public limiter, uses direct egress and pins the proven `2026.6.24` production
image by immutable digest. The `2026.7.16` candidate is intentionally not used:
DuckDuckGo Images returned access-denied failures after benchmark load.

```yaml
server:
  limiter: false
  public_instance: false
  image_proxy: false
  method: POST
search:
  safe_search: 0
  formats: [html, json]
```

Do not expose this limiter-free instance or point searchy at a public instance.
Telegram fetches media itself, so `IMAGE_PROXY` stays off while SearXNG is
internal-only.

### Requests and pools

searchy sends form-encoded `POST /search` with `q`, `format=json`, `engines`,
`pageno`, `safesearch` and `language`. Query text therefore does not appear in
access URLs. `categories` is never sent because it would fan out to every engine
in the category.

For requested categories, core and discovery pools run in parallel:

- Core images: Bing and DuckDuckGo.
- Core videos: YouTube, DuckDuckGo Videos, Dailymotion and Bing Videos.
- Discovery images: FindThatMeme, Pinterest, Giphy, Frinkiac and Wikimedia.
- Discovery videos: Bilibili and PeerTube.

Core lists use `ENGINES_IMAGES` and `ENGINES_VIDEOS`; discovery lists use
`ENGINES_IMAGES_DISCOVERY` and `ENGINES_VIDEOS_DISCOVERY`. Missing pinned lists
are rejected before contacting SearXNG.

The saved user language is passed per request and is part of the cache key.
Chinese maps to SearXNG's search locale `zh-CN`; the other supported searchy
codes map directly.
An explicit `LANGUAGE` environment value overrides all users. When a non-English
core response is weak, searchy adds one English core request. It does not run a
second discovery request.

### Legacy normalization

SearXNG `score`, `positions` and every confirming `engine` are preserved.
Dimensions come from `width` and `height`, with `resolution` as fallback.

Image results prefer a reliable HTTPS thumbnail. Trusted origin CDNs may use the
higher-resolution original. Video cards require an HTTPS cover and page URL.
Candidate URLs are checked in order, protocol-relative URLs become HTTPS, and
plain HTTP is upgraded only for an explicit Bilibili/CDN allowlist. The final
strict HTTPS validation remains mandatory because one malformed URL can make
Telegram reject the complete inline answer.

### Legacy ranking

Duplicates are merged by stable URL hash. The ranking score is:

- 55% normalized SearXNG score or reciprocal-rank fusion, whichever is higher;
- 25% query-token coverage in the title, with a small ordered-phrase boost;
- 15% consensus across up to three engines;
- 5% media dimensions and quality.

Equal scores retain SearXNG order and then use the stable result ID. Mixed search
keeps a 50/50 image/video balance while results exist in both categories. The
discovery target is 30%, rising to 50% for a weak core category. Weakly matching
discovery items are moved below the first page instead of displacing relevant
core results. In the first ten, each host is capped at two. The cap relaxes one
result at a time when the only alternative would replace a strongly matching
video with unrelated cross-host noise. Later results use a 40% host cap that is
also relaxed only when needed.

A core category is weak when it has fewer than ten unique results, fewer than
three relevant titles in its top ten, more than 60% of its top ten from one host,
or fewer than twenty results alongside degraded engines.

### Legacy cache, failures and privacy

The LRU key contains normalized query, categories, page and language.
`singleflight` collapses identical concurrent work. Transport failures are never
cached. If one primary pool fails, the other can still answer; two failures
produce the existing empty result behavior.

Logs contain pool, locale, timing, raw/usable counts and degraded-engine state,
but never query text. Analytics remain unchanged: counts, timings, category,
result type and the primary engine only. No title, URL or query is persisted.

## Synthetic benchmark

`cmd/searchbench` uses 12 exact, 12 rare or meme-oriented, and 12 multilingual
synthetic queries. It reads no production history and emits JSON to stdout.
Use native alone without SearXNG, or compare its first page with the current
SearXNG aggregator:

```sh
go run ./cmd/searchbench -mode native -summary-only

go run ./cmd/searchbench \
  -url http://localhost:8080 \
  -mode compare-native \
  -summary-only
```

`native` and `compare-native` measure the first engine page, capped at 24 results,
with cold retrieval state per distinct case and no native-to-SearXNG fallback.
They exclude debounce, Telegram handler work, vido-link preparation and client
thumbnail loading. `-mode compare` still compares the historical `v0.1.0`
SearXNG interleave with the current SearXNG aggregator, without native retrieval.

The report separates exact, rare and multilingual groups and includes keyword
relevance@10, discovery count@20, host diversity, usable HTTPS ratio, empty
count, failed/degraded counts, median, p90, p95 and maximum latency. Keyword relevance is a title-matching heuristic,
not an assessment of actual visual relevance. Native case reports also expose
degraded status and whether a later page is available. Run without
`-summary-only` to inspect top-ten titles and media/source URLs; actual Telegram paging, image delivery
and the DM/group/topic/vido matrix still need test-bot verification before release.
