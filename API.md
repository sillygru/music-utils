# music-utils API

A public, no-authentication API for music metadata, lyrics, and cover-art URLs.

**Base URL:** `https://music.gru0.dev/api/`

No API key, no registration, no authentication. All responses are JSON.
Self-hosted instances serve the identical endpoints at the same paths — see
[Self-hosting](#self-hosting) at the bottom.

## Quick start

```sh
curl 'https://music.gru0.dev/api/metadata/get?track_name=Paranoid%20Android&artist_name=Radiohead'
```

```js
const res = await fetch(
  'https://music.gru0.dev/api/lyrics/get?track_name=No%20Surprises&artist_name=Radiohead'
);
const data = await res.json();
console.log(data.plainLyrics);
```

## Conventions

- **Errors** are always `{"code": <http_status>, "message": "<description>"}`.
- **Status codes:** `200` ok · `400` invalid input · `404` not found ·
  `429` rate limited · `503` upstream temporarily busy · `500` internal error.
- **Rate limits** apply per client IP (see [Rate limits](#rate-limits)).
  `429` and `503` responses carry a `Retry-After` header — honor it.
- **Compression:** responses over 1 KB are gzipped for clients that send
  `Accept-Encoding: gzip`. Browsers and most HTTP libraries do so on their own.
- **CORS:** the API is callable directly from browsers
  (`Access-Control-Allow-Origin: *`).
- **Etiquette:** send a descriptive `User-Agent` with contact information
  (e.g. `my-app/1.0 (+https://example.com)`). The API proxies keyless upstream
  sources with strict rate caps, so heavy or abusive usage degrades it for
  everyone.- **IDs:** `id` values are local row identifiers. They are stable within an instance but are not guaranteed to match across instances.
- **Name cleanup:** exact and search lookups remove common media-library filename extensions and source/style labels such as `Official Music Video`, `AMV`, `Visualizer`, `Lyrics`, `Nightcore`, `Hardstyle`, `Sped Up`, and `Slowed`. When `artist_name` is omitted, common `Artist - Song` and `Artist ｜ Song` filenames are split automatically. An explicit artist is authoritative; provider-canonical names are returned in successful responses.

## Endpoints

| Endpoint | Description |
| --- | --- |
| `GET /api/healthz` | Health check (not rate limited) |
| `GET /api/version` | Server version (not rate limited) |
| `GET /api/metadata/get` | Exact metadata lookup; resolves upstream on a miss |
| `GET /api/album/get` | Album details with its tracks in order |
| `GET /api/metadata/search` | Multi-provider metadata search; returns several results |
| `GET /api/metadata/get` | Top metadata result; returns one object |
| `GET /api/cover/search` | Free-text or typed cover search across artists, albums, and songs |
| `GET /api/cover/get` | Top cover result; returns one object |
| `GET /api/cover/artist` | Artist cover top result, with provider results included |
| `GET /api/cover/album` | Album cover top result, with provider results included |
| `GET /api/lyrics/get` | Exact/top lyrics lookup; returns one object |
| `GET /api/lyrics/search` | Multi-result lyrics search across the local catalog and enabled upstream providers |
| `GET /api/lyrics/find` | Find a song by a line of its lyrics |
| `POST /api/batch` | Metadata, covers, and lyrics for up to 50 tracks at once |
| `GET /api/stats/requests-today` | Requests served in the last 24 hours (rolling window, opt-in) |
| `GET /api/stats/metadata` | Songs with cached metadata (opt-in) |
| `GET /api/stats/lyrics` | Songs with cached lyrics (opt-in) |
| `GET /api/stats/covers` | Cached cover entries, with song/album/artist breakdown (opt-in) |
| `GET /api/stats/total` | Everything cached summed: metadata + lyrics + covers (opt-in) |
| `GET /api/stats/songs` | Distinct individual track names cached (opt-in) |
| `GET /api/stats/providers` | Recent success rate and speed of each upstream provider (opt-in) |

## `GET /api/healthz` and `GET /api/version`

- `GET /api/healthz` → `{"status":"ok"}` — liveness probe; never rate limited.
- `GET /api/version` → `{"version":"v0.6.0"}` — never rate limited.

## `GET /api/stats/requests-today`

How many requests the instance has served in the last 24 hours. It is a
rolling window: requests drop off continuously as they pass 24 hours old,
rather than the count resetting at a fixed time of day. The count is seeded
from the request log at startup and updates live, so it survives restarts.
Its own requests are excluded, so polling it does not inflate the number.

Example response:

```json
{
  "requestsToday": 4123
}
```

This endpoint is **opt-in** (`REQUESTS_TODAY_ENABLED=true`) and defaults to
off; when disabled it returns `404`. It depends on the request log
(`REQUEST_LOG_ENABLED`) for a real count and reports `0` when logging is
turned off. Subject to the same per-IP rate limits as the rest of `/api/*`.
Like every `/api/stats/*` endpoint, its requests are never written to the
request log database.

## `GET /api/stats/metadata`, `/api/stats/lyrics`, `/api/stats/covers`, `/api/stats/total`, `/api/stats/songs`

How many songs are cached, split by cache. Each endpoint is individually
**opt-in** through the `STATS_ENDPOINTS` environment variable
(`metadata,lyrics,covers,total,songs,providers`, or `all` for every endpoint) and
defaults to off; when an endpoint is not enabled it returns `404`. These are
pure local cache counts — no upstream calls ever happen. Their requests are
never written to the request log database, and they are subject to the same
per-IP rate limits as the rest of `/api/*`.

Example responses:

```json
{ "metadataSongs": 51234 }

{ "lyricsSongs": 48177 }

{
  "covers": 6611,
  "songCovers": 4420,
  "albumCovers": 1174,
  "artistCovers": 1017
}

{
  "total": 106022,
  "metadata": 51234,
  "lyrics": 48177,
  "covers": 6611
}

{ "songs": 48453 }
```

Semantics:

- `metadataSongs` — rows in the metadata cache (`tracks`): every cached song,
  including songs whose cache entry only carries lyrics or a cover.
- `lyricsSongs` — songs with a cached lyrics association. Sharing one lyrics
  row between songs still counts each song once.
- `covers` = `songCovers` + `albumCovers` + `artistCovers`. `songCovers` counts
  songs whose metadata cache carries a cover URL; `albumCovers`/`artistCovers`
  count positive album and artist cover entries. Checked-miss rows (no art
  found) are never counted.
- `total` = `metadata` + `lyrics` + `covers`, the unified amount of everything
  cached (a song in several caches counts once per cache).
- `songs` — distinct individual track names cached (case-insensitive), so a
  song cached in several caches is still counted once.

## `GET /api/stats/providers`

How each upstream provider has been answering, to spot one that broke. Opt-in
with `providers` in `STATS_ENDPOINTS` (included in `all`).

```json
{
  "windowMinutes": 60,
  "providers": [
    {
      "name": "deezer",
      "status": "ok",
      "requests": 120,
      "successRate": 0.99,
      "averageMs": 84,
      "errors": {"timeout": 1},
      "lastSuccess": "2026-12-24T18:00:00Z",
      "lastFailure": "2026-12-24T17:21:09Z",
      "lastError": "timeout"
    }
  ]
}
```

- `status` — `ok`; `degraded` when under 90% of requests succeeded; `down` when
  the last three all failed; `idle` when there were none in the window.
- A provider answering that it does not have a song (HTTP 404) is a success.
  Only the HTTP status is judged, so one that reports errors inside a `200`
  response still counts as working.
- `averageMs` is the time to a successful response, without time spent waiting
  for a rate-limit slot.
- Counts cover this server process only: they start over on a restart and do
  not include separately run batch jobs. Only enabled providers are listed.

## Match confidence

`/api/metadata/get`, `/api/lyrics/get`, `/api/album/get`, and song answers of
`/api/cover/get` include `confidence`: how well the song that was found agrees
with the one you asked for, from `0` to `1`. The same applies inside a batch.

| `confidence` | Meaning |
| --- | --- |
| `0.9` and up | The names agree, apart from details such as a featured artist or a remaster note. |
| `0.7`–`0.9` | Probably right: a small spelling difference, or a length that is off. |
| below `0.7` | Worth checking: no artist was given, or the artist, title, or version differs. |

- Send `artist_name`, and `duration` where accepted. A title alone scores about
  `0.65` even when it matches, because many songs share a title.
- A different version lowers the score: asking for a nightcore edit or a live
  recording and getting the original gives about `0.6`.
- Metadata found by `isrc` is always `1`. Metadata that no provider has
  confirmed yet is at most `0.5`.
- It compares names and lengths only. It cannot tell whether the lyrics
  themselves are correct.
- Search results, and album and artist covers, have no `confidence`.

## `GET /api/metadata/get`

Exact song lookup by title and artist. Serves the cached record when
available; on a miss it resolves through the upstream providers (iTunes, then
Deezer), stores the result, and returns it. A cover URL is included when a
provider returns one.

A miss is queued for the server's automatic metadata backfill, which retries it
immediately while the track is still a recent request. A `404` is therefore not
permanent: retry before treating a track as unknown, which is what its message
says.

Query parameters:

- `track_name` — required unless `isrc` is given.
- `artist_name` — recommended.
- `isrc` — optional exact recording code, such as `GBAYE9200070` (hyphens and
  lower case are accepted). It is tried first; if nobody knows it and
  `track_name` is given, the names are used instead. Uncached ISRCs are
  resolved through Deezer.
- `album_name` — optional narrowing hint.
- `duration` — optional non-negative seconds hint.

Example response:

```json
{
  "id": 42,
  "trackName": "Paranoid Android",
  "artistName": "Radiohead",
  "albumName": "OK Computer",
  "duration": 383,
  "genre": "Alternative",
  "year": 1997,
  "releaseDate": "1997-05-28T07:00:00Z",
  "isrc": "GBSTW9700021",
  "musicbrainzRecordingId": "…",
  "musicbrainzReleaseId": "…",
  "musicbrainzReleaseGroupId": "…",
  "musicbrainzArtistId": "…",
  "coverUrl": "https://is1-ssl.mzstatic.com/…/600x600bb.jpg",
  "metadataSource": "itunes",
  "coverUrlSource": "itunes"
}
```

| Field | Type | Description |
| --- | --- | --- |
| `id` | integer | Local track ID. |
| `trackName` | string | Song title. |
| `artistName` | string | Artist name. |
| `albumName` | string | Album/release title. |
| `duration` | number | Seconds. |
| `genre` | string | Best available genre/tag (omitted when unknown). |
| `year` | integer | Release year (omitted when unknown). |
| `releaseDate` | string | Provider release date (omitted when unknown). |
| `isrc` | string | ISRC, when available. |
| `musicbrainzRecordingId` | string | Canonical recording MBID, when available. |
| `musicbrainzReleaseId` | string | Selected release MBID, when available. |
| `musicbrainzReleaseGroupId` | string | Release-group MBID, when available. |
| `musicbrainzArtistId` | string | Primary artist MBID, when available. |
| `coverUrl` | string | Cover URL returned by a provider, when available. |
| `metadataSource` | string | Metadata provenance: `itunes`, `deezer`, or user-provided. |
| `coverUrlSource` | string | Artwork provenance: `itunes` or `deezer`, when a cover URL is present. |

Responses: `200` metadata object · `400` invalid/missing input · `404` not
found · `429` rate limited · `503` upstream busy · `500` internal error.

## `GET /api/album/get`

An album's tracks in playing order. Served from cache when known; otherwise
resolved through Deezer, then iTunes, and stored for 30 days. Its tracks are
stored too, so looking them up afterwards (for example with
[`/api/batch`](#post-apibatch)) finds their metadata in the cache.

Query parameters: required `album_name`; optional `artist_name`, which is
strongly recommended. Without an artist only an exact title matches; with one,
an edition such as `OK Computer (Deluxe)` is accepted when the plain title is
not available.

```sh
curl 'https://music.gru0.dev/api/album/get?artist_name=Radiohead&album_name=OK%20Computer'
```

```json
{
  "albumName": "OK Computer",
  "artistName": "Radiohead",
  "releaseDate": "1997-06-17",
  "year": 1997,
  "genre": "Alternative",
  "duration": 3207,
  "coverUrl": "https://…",
  "source": "deezer",
  "trackCount": 12,
  "tracks": [
    {
      "discNumber": 1,
      "trackNumber": 1,
      "trackName": "Airbag",
      "artistName": "Radiohead",
      "duration": 287,
      "isrc": "GBAYE9701274"
    }
  ]
}
```

`trackNumber` restarts on every disc. `isrc` is present when the source is
`deezer`; iTunes does not provide it. The first request for an album takes
several paced upstream calls, so allow it around ten seconds.

Responses: `200` album object · `400` missing `album_name` · `404` not found
(remembered for 24 hours) · `429` rate limited · `503` upstream busy or failing ·
`500` internal error.

## `GET /api/metadata/search`

Searches the local catalog and merges matching results from iTunes and
Deezer. Results are deduplicated by track, artist, and album; each result
retains its provider provenance. The final response is a JSON array.

Local results are ranked by relevance rather than by the order they were
cached, and deduplication happens before `limit` is applied, so a page holds
`limit` distinct tracks. Rows carrying a real album, duration, genre, year, and
cover outrank a bare stub of the same song.

When the strict match — which requires every word of the query to appear in the
title, artist, album, or genre — returns fewer rows than `limit`, a relaxed
local pass runs before any provider is considered. It matches rows containing
*any* query word, ranks them the same way, and keeps only those covering at
least half the query words with at least one of them in the title or album. A
typo or an abbreviation therefore resolves from the cache instead of costing a
provider round trip.

The endpoint is local-first. When the local catalog already fills `limit`, the
providers are not consulted at all. When it holds some results, they are
returned immediately and the provider fan-out continues in the background,
persisting its answers for the next request; the response is not delayed
waiting for it. Only a search with nothing local to show waits on the provider
fan-out, bounded to the same 3s window lyrics uses. Provider results are
persisted, so a repeated query is served entirely from the local database and a
`/api/metadata/get` for a resolved track becomes a local hit. Concurrent
requests for the same query share one fan-out.

Query parameters:

- `q`, or one or more of `track_name`, `artist_name`, `album_name`, `genre`.
- `limit`, default `20`, range `1–50`.

```sh
curl 'https://music.gru0.dev/api/metadata/search?q=radiohead&limit=20'
```

Responses: `200` JSON array of metadata objects (possibly empty) · `400`
invalid input · `429` rate limited · `500` internal error.

## `GET /api/cover/get`

Returns the top cover result as one object. Use `type=artist`, `type=album`,
or `type=song`. A song request without `type` defaults to `song` for
compatibility.The endpoint checks local caches before resolving the provider chain. Album
and artist responses include a `results` array with every cached provider URL;
song responses keep the single-object shape.

Query parameters: `type` is optional and defaults to `song`; `track_name` is
required for songs and `album_name` for albums. `artist_name` is optional for
songs and albums — when omitted, the title/album is searched on its own
(iTunes and Deezer resolve name-only lookups; Last.fm still needs an artist).
`artist_name` is required for `type=artist`.
A request with an `isrc` and no `track_name` uses the names of that recording.

Example response:

```json
{
  "id": 42,
  "trackName": "Paranoid Android",
  "artistName": "Radiohead",
  "albumName": "OK Computer",
  "coverUrl": "https://is1-ssl.mzstatic.com/…/600x600bb.jpg",
  "coverUrlSource": "itunes"
}
```

Responses: `200` cached cover · `400` invalid input · `404` not cached ·
`429` rate limited · `500` internal error.

## `GET /api/cover/search`

Two search modes, both returning a JSON array of cover results.

**Free-text search (default when `q` is set):** searches songs, albums, and
artists for one query and merges the results, interleaved so no type crowds
out the others. Each result carries an `entityType` (`song`, `album`, or
`artist`) plus the usual `trackName`/`artistName`/`albumName`,
`coverUrl`, and `coverUrlSource` fields. Songs come from iTunes and Deezer's
free-text search; albums and artists from Last.fm, iTunes, and Deezer. Add
`type=artist`, `type=album`, or `type=song` to narrow the free-text search to
one kind.

**Structured search (when `q` is omitted):** `type` is required and selects
which artwork to look up:

```sh
# Free-text, mixed: songs + albums + artists
curl 'https://music.gru0.dev/api/cover/search?q=hotel+california&limit=10'
# Free-text narrowed to one kind
curl 'https://music.gru0.dev/api/cover/search?q=radiohead&type=artist'
# Structured per-type search
curl 'https://music.gru0.dev/api/cover/search?type=artist&artist_name=Radiohead'
curl 'https://music.gru0.dev/api/cover/search?type=album&album_name=OK%20Computer'
curl 'https://music.gru0.dev/api/cover/search?type=song&track_name=No%20Surprises'
```

`artist_name` is optional in structured song/album searches, same as
`/api/cover/get`. `limit` defaults to `10`, range `1–50`; it caps the final
merged array.

Responses are cached whole, per canonical query (entity kind, query, and
`limit`), in the cover database for 24 hours. Empty results are cached too, so a
query that has already been answered with nothing is not re-asked. The cache is
durable, so a repeat is served without contacting a provider even after a
restart. Concurrent requests for the same query share one provider fan-out.

## `GET /api/cover/artist`

Returns artist artwork as a cover URL. On a miss it resolves the provider chain
(Last.fm → iTunes → Deezer) in order, caches **every plausible provider URL**
(not just the winner) in the cover database, and returns the winner as
`coverUrl`. If the winner later dies, a still-live cached alternate is served
without contacting any provider.

Query parameter: required `artist_name`.

Example response:

```json
{
  "id": 1,
  "entityType": "artist",
  "artistName": "Radiohead",
  "coverUrl": "https://is1-ssl.mzstatic.com/…/600x600bb.jpg",
  "coverUrlSource": "itunes",
  "results": [
    {
      "entityType": "artist",
      "artistName": "Radiohead",
      "coverUrl": "https://is1-ssl.mzstatic.com/…/600x600bb.jpg",
      "coverUrlSource": "itunes"
    }
  ]
}
```

Responses: `200` JSON array (possibly empty) · `400` invalid input · `429` rate
limited · `503` upstream busy · `500` internal error.

The artist and album endpoints also expose the selected top-level cover for
backward compatibility and include a `results` array containing every cached
provider URL — the full list is served from the store on cache hits, not just
on the first lookup. Use `/api/cover/search` when you only want the array.

## `GET /api/cover/album`

Album artwork, with the same enrichment, variant caching, and `results`
behavior as `/api/cover/artist`: every plausible provider URL is cached and the
winner is returned as `coverUrl`.

Query parameters: required `album_name`; `artist_name` is optional. When the
artist is omitted the album is searched on its own as a best-effort lookup
(Last.fm still needs an artist, so name-only results come from iTunes and
Deezer); the first exact-title match wins.

Example response:

```json
{
  "id": 1,
  "entityType": "album",
  "artistName": "Radiohead",
  "albumName": "OK Computer",
  "coverUrl": "https://e-cdns-images.dzcdn.net/…/xl.jpg",
  "coverUrlSource": "deezer",
  "results": [
    {
      "entityType": "album",
      "artistName": "Radiohead",
      "albumName": "OK Computer",
      "coverUrl": "https://e-cdns-images.dzcdn.net/…/xl.jpg",
      "coverUrlSource": "deezer"
    }
  ]
}
```

Responses: `200` cover URL · `400` invalid input · `404` provider miss
(memoized for 24 hours) · `429` rate limited · `503` upstream busy · `500`
internal error.

## `GET /api/lyrics/get`

Exact lyrics lookup. Serves cached lyrics when available; on a miss it
consults every enabled lyrics provider in parallel — LRCLIB, BetterLyrics
(TTML), KuGou, LyricsPlus, LrcRed (TTML), AMLL (TTML), Paxsenix (Apple Music),
NetEase, plus YouTube (official shelf + transcript), Limusic and SimpMusic
when a `video_id` hint is supplied, plus Apple Music TTML and/or official
Musixmatch when enabled — races them within a 3s response window, and caches
every result. Late providers that finish after the window still persist for
later requests.

Query parameters: `track_name`, or an `isrc` on its own; optional
`format` (see [Lyrics as a file](#lyrics-as-a-file)), `artist_name`, `album_name`, non-negative `duration`, `include_rich_sync=true` with optional
`sync_type=word|syllable|richsync`, and optional `video_id` (YouTube videoId,
`^[A-Za-z0-9_-]{6,16}$`; invalid values are ignored). Text providers receive
at most `track_name`, `artist_name`, and `album_name`; `duration` is used
only for local cache matching and is never forwarded, while `video_id` is
forwarded only to YouTube. When `artist_name`/`album_name`
are omitted, the server first queries providers with exactly what was
supplied and only retries once with artist/album backfilled from cached
metadata if that finds nothing. Without `include_rich_sync=true`, the response contains the available plain and/or line-synchronized lyrics. With `include_rich_sync=true`, the server additionally includes syllable- or word-synchronized `richSync` when available, while preserving clean standard `plainLyrics` and `syncedLyrics` (standard LRC without voice tags).

Example response:

```json
{
  "id": 42,
  "name": "No Surprises",
  "trackName": "No Surprises",
  "artistName": "Radiohead",
  "albumName": "OK Computer",
  "duration": 229,
  "instrumental": false,
  "plainLyrics": "A heart that's full up like a landfill…",
  "syncedLyrics": "[00:00.00] A heart that's full up like a landfill…"
}
```

| Field | Type | Description |
| --- | --- | --- |
| `id` | integer | Local track ID. |
| `name` | string | Display name; always mirrors `trackName`. |
| `trackName` | string | Song title. |
| `artistName` | string | Artist name. |
| `albumName` | string | Album/release title. |
| `duration` | number | Seconds. |
| `instrumental` | boolean | True for instrumental tracks (lyrics fields empty). |
| `plainLyrics` | string | Plain-text lyrics. |
| `syncedLyrics` | string | Timestamped LRC lyrics, when available (clean standard LRC without voice tags). |
| `richSync` | object | Source-native word/syllable synchronized payload; included when `include_rich_sync=true` and a provider has genuine word-level timing. |
| `richSync.content` | object | Compact parsed rich-sync JSON with `title`, `artist`, `duration`, and `lines`. Each line is `[begin, end, text, words]`; each word is `[begin, end, text]`. |
| `richSync.content.title` | string | Song title, when present. |
| `richSync.content.artist` | string | Artist name, when present. |
| `richSync.content.duration` | number | Song duration in seconds. |
| `richSync.content.lines` | array | Timed line tuples; word timestamps are nested in the fourth item. |
| `richSync.format` | string | `json` for the compact server representation. |
| `richSync.syncType` | string | Synchronization level such as `word`, `syllable`, or `richsync`. |
| `richSync.source` | string | Provider name, currently `unison`. |

A rich response has this compact content shape:

```json
{
  "title": "Somebody's Pleasure",
  "artist": "Aziz Hedra",
  "duration": 223.98,
  "lines": [
    [7.184, 13.436, "I've been so busy, ignoring, and hiding", [
      [7.184, 7.532, "I've"],
      [7.532, 7.819, "been"],
      [7.819, 8.112, "so"],
      [8.112, 9.420, "busy"]
    ]]
  ]
}
```

The response intentionally does not include LRCLIB's redundant `lyricsfile`
YAML field. Rich payloads are cached separately in the lyrics database as
compact JSON, and existing TTML rows are converted asynchronously after
startup. Standard `plainLyrics` and clean `syncedLyrics` are always returned
alongside `richSync` for client compatibility and fallbacks. Payloads without
word-level timing are never treated or stored as word-synced rich lyrics.

### Lyrics as a file

Add `format` to get a file instead of JSON:

| `format` | Contents |
| --- | --- |
| `json` | Default; the object above. |
| `lrc` | Line-timed LRC with title, artist, and album tags. |
| `srt` | SubRip subtitles, for video editors and players. |
| `ttml` | TTML, with word timing when a provider has it (`include_rich_sync` is implied), otherwise line timing. |
| `txt` | Plain text. |

```sh
curl -OJ 'https://music.gru0.dev/api/lyrics/get?track_name=No%20Surprises&artist_name=Radiohead&format=lrc'
```

Files are UTF-8 and named `Artist - Title.ext` through `Content-Disposition`.
When only untimed lyrics are known, the timed formats answer `404`; `txt` still
works. Errors are JSON in every format. Batches always return JSON.

Responses: `200` lyrics object or file · `400` invalid/missing input · `404` not
found (memoized for 24 hours) · `429` rate limited · `503` upstream busy ·
`500` internal error.

## `GET /api/lyrics/search`

Searches the local catalog and merges it with every enabled lyrics provider —
LRCLIB plus BetterLyrics, KuGou, LyricsPlus, LrcRed, AMLL, Paxsenix and NetEase
on structured hints, and YouTube, Limusic and SimpMusic when a `video_id` hint
is supplied — plus any cached local
rows. Each result carries the compact fields `id`, `name`, `trackName`,
`artistName`, `albumName`, `duration`, `instrumental`, `plainLyrics`, and
`syncedLyrics` when available. The redundant LRCLIB `lyricsfile` YAML field is
not returned.

Query parameters: `q`, or one or more of `track_name`, `artist_name`,
`album_name`; optional `limit` from `1–50`, default `20`, and optional
`video_id` hint for the video-keyed providers. `q` is passed to
LRCLIB's `/api/search` and the structured hints to the other providers; the server applies the final limit after merging. Direct provider results are also merged when enabled.
The optional `include_rich_sync=true` (also accepts `1` or `yes`) enriches
results with the same opt-in `richSync` object as `/api/lyrics/get`, and
`sync_type=word|syllable|richsync` selects a cached synchronization variant.
When rich sync is requested and available, `richSync` is populated alongside
clean `plainLyrics` and `syncedLyrics`. Matching local tracks are preferred
over duplicate upstream release variants, and results with `syncedLyrics` or
`richSync` are placed before lyric-less results. LRCLIB search results are
persisted into the local metadata and lyrics caches, so a repeat search is
served locally after the first lookup; rich variants are stored separately and
reused when requested. For a local catalog hit with rich sync enabled, the
endpoint skips the upstream search entirely.

```sh
curl 'https://music.gru0.dev/api/lyrics/search?q=no%20surprises&limit=20'
```

Responses: `200` JSON array of lyrics objects (possibly empty) · `400`
invalid input · `429` rate limited · `500` internal error.

## `GET /api/lyrics/find`

Finds songs by words from their lyrics. It searches the lyrics this instance
already has and never asks upstream, so a song appears here once its lyrics have
been looked up. (To search by title or artist, use `/api/lyrics/search`.)

Query parameters: required `q`, the words you remember (the first 32 are used);
optional `limit` from `1` to `50`, default `20`.

```sh
curl 'https://music.gru0.dev/api/lyrics/find?q=the%20river%20kept%20my%20secret'
```

```json
[
  {
    "id": 42,
    "trackName": "Lanterns",
    "artistName": "Example Band",
    "albumName": "Example Album",
    "duration": 201,
    "matchedLyrics": "The river kept my secret",
    "exactMatch": true
  }
]
```

Each result has the fields of `/api/metadata/get`, plus the line or lines that
matched. Get the full lyrics from `/api/lyrics/get`.

- Songs containing exactly these words come first (`exactMatch: true`), across
  line breaks too. After them come songs with the words close together in any
  order.
- From four words up, one of them may be wrong or misspelled.
- Case, punctuation, and accents do not matter. Whole words are matched, so
  `danc` does not find `dancing`.
- Japanese and Chinese are written without spaces, so only a whole phrase as it
  stands between spaces or punctuation is found.
- After upgrading from a version without this endpoint, lyrics stored earlier
  are indexed in the background, about 3,000 songs per second. They show up in
  results as that proceeds.

Responses: `200` JSON array (possibly empty) · `400` missing `q` or invalid
`limit` · `429` rate limited · `503` the search took over five seconds · `500`
internal error.

## `POST /api/batch`

Looks up as many as **50 tracks** in one request: metadata, covers, lyrics, or any mix.

| Body field | Required | Description |
| --- | --- | --- |
| `tracks` | yes | 1–50 objects with `track_name` or `isrc` (one is required), `artist_name`, `album_name`, `duration`, `video_id`, and an optional string `id` that is echoed back. |
| `include` | no | Any of `metadata`, `cover`, `lyrics`. Default `["metadata"]`. |
| `include_rich_sync`, `sync_type` | no | As on `/api/lyrics/get` (`include_rich_sync` is a JSON boolean); applied to every track. |

```sh
curl -X POST 'https://music.gru0.dev/api/batch' \
  -H 'Content-Type: application/json' \
  -d '{
    "include": ["metadata", "lyrics"],
    "tracks": [
      {"id": "1", "track_name": "No Surprises", "artist_name": "Radiohead"},
      {"id": "2", "track_name": "Karma Police", "artist_name": "Radiohead"}
    ]
  }'
```

```json
{
  "pending": 1,
  "retryAfter": 5,
  "results": [
    {
      "id": "1",
      "metadata": {"status": "ok", "data": {"id": 12, "trackName": "No Surprises"}},
      "lyrics": {"status": "ok", "data": {"id": 12, "plainLyrics": "..."}}
    },
    {
      "id": "2",
      "metadata": {"status": "ok", "data": {"id": 13, "trackName": "Karma Police"}},
      "lyrics": {"status": "pending"}
    }
  ]
}
```

`results` has one entry per track, in request order. `data` is exactly what
`/api/metadata/get`, `/api/cover/get` (song cover), or `/api/lyrics/get`
returns for that track (shortened above). Each lookup has its own `status`, so
one bad track never fails the batch:

| `status` | Meaning |
| --- | --- |
| `ok` | Found; see `data`. |
| `pending` | Not cached yet and being fetched in the background. Ask again. |
| `not_found` | Nothing found. |
| `invalid` | Bad input for this track; see `message`. |
| `rate_limited`, `busy` | Not looked up: your upstream budget is spent, or the upstream queue is full. Ask again after this lookup's `retryAfter` seconds. |
| `error` | Internal error. |

Cached tracks are answered right away. When `pending` is above zero, wait
`retryAfter` seconds and send **only the unfinished tracks** again, with the
same fields: that picks up the running lookup instead of starting another.
Uncached tracks resolve gradually because upstream sources are paced, so a
large batch of them can take a few minutes.

Responses: `200` with per-track statuses · `400` invalid body · `413` body over
256 KB · `429` rate limited (the whole batch; nothing was looked up).

**Every track counts as one request** toward the rate limits, whatever
`include` asks for — see [Rate limits](#rate-limits).

## Rate limits

Current public policy, applied per client IP:

- **20 requests/second** and **600 requests/minute** on all `/api/*` endpoints.
- **A batch counts as one request per track**, not one per call. A batch is
  admitted whole or refused whole. One with more than 20 tracks borrows from the
  following seconds: after 50 tracks, further requests get `429` for about two
  seconds. A malformed batch counts as one request.
- **Cache hits do not consume the stricter upstream budget below**, but every
  `/api/*` request counts toward the per-IP limits above.
- Only requests that miss the cache and actually fetch from an upstream
  source count against a separate, stricter cap: **60 upstream-triggering
  requests/minute**. A client that repeatedly queries content the API does
  not have will hit this second cap and receive `429`. Batches spend this
  budget per uncached lookup, exactly as single requests do.
- When the shared upstream queue is saturated, new misses wait for a slot
  (up to `FALLBACK_QUEUE_WAIT_MS`) and then fail fast with `503` instead of
  queueing indefinitely — retry after the `Retry-After` interval.

`/api/healthz` and `/api/version` are never rate limited. Limit values are current
policy and may be adjusted; always honor `Retry-After` rather than assuming
fixed numbers.

## Caching and data notes

- **Request logging is server-side operational data.** Instances may record
  every request (timestamp, endpoint, params, status, cache/upstream outcome,
  and split timings) into a dedicated, storage-optimized local database. This
  data is never served by the API and is never included in seed dumps —
  clients' query parameters stay on the instance's own disk, subject to its
  retention policy (see the deployment guide).
- The catalog grows as content is requested; popular content is served from
  cache, while obscure content may take a moment on its first request.
- **Not-found results are memoized for 24 hours** (lyrics in memory, cover
  misses in the store). Re-requesting a missing song within the window will
  not trigger another upstream lookup — retrying in a tight loop is both
  pointless and rate-limited.
- **Cover URLs are CDN links, not image data.** They can rotate or expire at
  the CDN over time. If a client renders a broken image, re-request the
  endpoint — stale URLs are re-resolved automatically. The API never serves
  or stores image bytes.
- **Album and artist covers keep every provider URL.** Lookups cache all
  plausible results (Last.fm, iTunes, Deezer), serve the best as `coverUrl`,
  and return the full list in `results` — on cache hits too. If the winner
  URL dies, a live cached alternate is promoted without an upstream call.

## Self-hosting

The server is open source (MIT) and ships as a single static binary. A
self-hosted instance serves the exact same endpoints at the same paths —
clients only need a different base URL. See the project repository's
README and deployment guide for configuration and operations.
