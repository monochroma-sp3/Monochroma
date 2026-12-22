# Tidal Integration: In Depth


- [How the Tidal Integration Works](#how-the-tidal-integration-works)
- [Technical Architecture](#technical-architecture)
  - [Tidal module](#tidal-module-coretidal)
  - [How streaming works](#how-streaming-works)
  - [Virtual library model](#virtual-library-model)
  - [Backend overview](#backend-go)
  - [Frontend overview](#frontend-react--typescript)
  - [Database](#database)
  - [API endpoints](#api-endpoints)

---

## How the Tidal Integration Works

Tidal content lives in a **virtual library** (`tidal://virtual`) inside the same SQLite database as your local tracks. Everything is baked into the same binary.

The integration is **Just-In-Time (JIT)**: content is fetched from Tidal and synced into the local database on demand, so any Subsonic client or the built-in web UI discovers Tidal results automatically when you search.
This is also the reason why the catalogue looks empty at first: it grows as you search more and more songs.

```
User searches "Radiohead"
       │
       ▼
JIT Middleware (REST) ──► api.tidal.com ───► Parallel search: tracks + albums + artists
or Subsonic search                               │
       │                                         ▼
       │                             Upsert into local SQLite DB
       │                              (artist / album / media_file rows,
       │                               tagged with external_source="tidal")
       ▼
Normal DB query returns local + Tidal results together
Tidal tracks ranked by popularity score, local tracks ranked by BM25 relevance
```

When a Tidal track is played:

```
Media streamer sees ExternalSource="tidal"
       │
       ▼
client.StreamAudio() ──► GET /v2/trackManifests/{id} on openapi.tidal.com
       │                    (formats: FLAC_HIRES / FLAC, AAC only as last resort)
       ▼
DASH manifest (FLAC in fragmented MP4) ──► re-wrapped as a native .flac:
   "fLaC" + Tidal's STREAMINFO + SEEKTABLE + FLAC frames copied byte for byte
   (layout cached 5 min) → pieceReader → http.ServeContent → HTTP Range / seeking
       │
       └─ on failure: fallback to /v1/tracks/{id}/playbackinfo (BTS / DASH)
```

---
## Technical Architecture

### Tidal module (`core/tidal/`)

| File | Responsibility |
|------|---------------|
| `client.go` | Client for Tidal's API (`api.tidal.com/v1`), with the Android client's headers. Adds `countryCode` (from `[Tidal] CountryCode`), retries once after a token refresh on 401 and backs off on 429. Two pooled clients: `httpClient` (30 s timeout, JSON calls) and `streamClient` (no overall timeout, bounded dial/TLS/header timeouts). Shared via `sync.Once` so iOS AVPlayer's many short Range requests reuse TCP connections. |
| `auth.go` | OAuth credentials. Reads the token file (`[Tidal] TokenFile`, default `<DataFolder>/tidal_token.json`; same format as hifi-api's `token.json`, which is imported automatically), refreshes access tokens against `auth.tidal.com`, picks a random account per request when several are linked, reloads the file when it changes and persists rotated refresh tokens. |
| `login.go` | `navidrome tidal login`: Tidal's device login flow. Without `--client-id` it tries the same keys as hifi-api's `tidal_auth.py`: its built-in app key plus the public client-key gist (built-in key alone if the gist is unreachable). |
| `models.go` | All Tidal data types: `TidalTrack`, `TidalAlbum`, `TidalArtist`, manifest structs (BTS / DASH). Helper functions: `TidalCoverURL`, `TidalArtistImageURL`, `TidalTrackID`, `TidalAlbumID`, `TidalArtistID`. |
| `converter.go` | `TrackToMediaFile`, `AlbumToModel`, `ArtistRefToModel`. Maps quality → bitrate/codec/suffix. Extracts replay gain, explicit flag, multi-artist credits. |
| `sync.go` | JIT sync engine. `SyncSearch` fires three parallel searches (tracks + albums + artists) via `sync.WaitGroup`. Upserts results into `media_file` / `album` / `artist`. `GetOrCreateTidalLibrary` manages the virtual library row. 60 s dedup cache prevents hammering Tidal on repeat queries. |
| `discography.go` | Background discography sync: a single paced worker that imports every release and track of the artists found by searches or opened by users. See [Background discography sync](#background-discography-sync). |
| `lyrics.go` | On-demand lyrics. See [Lyrics](#lyrics). |
| `manifest.go` | Streaming path: `trackManifests` → DASH segments → native FLAC file (frames copied verbatim, STREAMINFO from the init segment's `dfLa` box, a SEEKTABLE point per segment) served by `pieceReader`, seekable. Falls back to Tidal's FLAC-in-MP4 if a segment has an unexpected structure, and serves AAC as MP4. Rejects DRM manifests and previews. |
| `quality.go` | Honest audio labels: `EstimateAudio` from Tidal's tags at import, a background probe (manifest + STREAMINFO) that stores the exact codec/sample rate/bit depth/bit rate, `RecordStreamedQuality` after a stream, and `SaveTrack`, which keeps measured values when a track is re-synced. |
| `dash.go` | DASH MPD parser. Base64-decodes the manifest XML, extracts initialization segment and media template, streams segments sequentially as an `io.Reader`. |
| `ranged_reader.go` | `io.ReadSeekCloser` over HTTP Range requests. Probes upstream size with `Range: bytes=0-0`. 6 s stall timeout for hung CDN connections. Enables `http.ServeContent` Range handling for seekable formats. |
| `popularity_cache.go` | 10-minute in-memory TTL cache (swept periodically, not size-bounded) for Tidal popularity scores (0–100). Used by search results to rerank Tidal tracks by popularity without a DB schema change. |

### How streaming works

When the media streamer sees `ExternalSource = "tidal"`:

1. `client.StreamAudio(ctx, tidalID, quality)` asks `trackManifests` (`manifest.go`) for the formats matching the quality: `HI_RES_LOSSLESS` (the default) → the best available, FLAC up to 24-bit/192 kHz, or CD-quality FLAC for tracks without a hi-res master; `LOSSLESS` → FLAC 16-bit/44.1 kHz; `HIGH` → AAC 320. AAC is requested only as the last resort, for tracks that have no lossless master.
2. Tidal sends FLAC as DASH: an init segment (MP4 header whose `dfLa` box holds the FLAC STREAMINFO, with the sample count and the audio MD5) and media segments (`moof` + `mdat` of plain FLAC frames). The head of every segment is probed (Range `0-8191`) to find where its frames start, and the track is served as a native FLAC file: `fLaC` + Tidal's STREAMINFO + a SEEKTABLE + the frames, byte for byte. Never decoded or re-encoded: `flac -t` on a download verifies the audio against Tidal's MD5. Every piece's size is known, so `http.ServeContent` answers Range requests (scrubbing, iOS AVPlayer), and offline downloads are real `.flac` files.
3. **Transcoding requests** are honoured by Tidal, never by ffmpeg (`stream.TidalQualityFor`): a lossy format (mp3/opus/aac, e.g. a mobile-data cap) gets Tidal's AAC 320, and FLAC limited to ≤ 48 kHz or 16 bits gets CD-quality FLAC. The Subsonic `transcodedSuffix` reports `m4a` accordingly.
4. **Labels** (`quality.go`): Tidal's `audioQuality` is capped by the client key, so a track is saved with an estimate from `mediaMetadata.tags` (`HIRES_LOSSLESS` → 24-bit, `LOSSLESS` → 16/44.1, neither → AAC), then a background probe stores the exact codec, sample rate, bit depth and bit rate seconds later, and each stream records the exact size. Measured rows are marked by `size > 0` and survive re-syncs.
5. **Why not `playbackinfo`:** with the Android client key it answers `LOSSLESS` with AAC 320 ("HIGH") for every track, and `HI_RES_LOSSLESS` with AAC for CD-quality tracks, while the library labels them FLAC. It is kept only as a fallback (logged as a warning, and as "Tidal served lossy audio" when it returns AAC). Tidal answers 403 (subStatus 4033) on either endpoint when the account has no paid subscription.

### Virtual library model

Tidal content is stored as normal rows in `media_file`, `album`, and `artist`, with two extra columns added by migration `20260418200000`:

```sql
external_source TEXT  -- "tidal"
external_id     TEXT  -- Tidal's numeric ID as a string
```

Track paths use the scheme `tidal://track/<id>`. A virtual library (`name="Tidal"`, `path="tidal://virtual"`) and a virtual root folder are created on first use so that Subsonic browse queries (which JOIN `media_file → folder`) see Tidal tracks.

The scanner explicitly skips the `tidal://virtual` library path so it never tries to stat virtual URLs.

IDs follow a stable naming scheme:
- Track: `tidal-track-<id>`
- Album: `tidal-album-<id>`
- Artist: `tidal-artist-<id>`

### JIT middleware

`tidalJITMiddleware` wraps every `GET /api/song`, `/api/album`, `/api/artist` request. It extracts the search query from the `_filter` JSON param (react-admin format) or direct `title`/`name` query params, then calls `SyncSearch` synchronously (blocking the request until the sync completes or its own internal timeout elapses) — throttled to once per 10 seconds per query — so the DB is populated before the response is served.

The Subsonic `search3` handler does the same but with a 60 s TTL and popularity-based reranking: local results keep their BM25 order; Tidal results are appended sorted by popularity DESC.

### Background discography sync

Searches only import what they match, so each artist they surface (artist hits and the main artist of track and album hits) is queued in `discography.go`. One worker processes one step at a time with a 500 ms pause, so playback and searches are not starved of Tidal's rate limit or SQLite's write lock:

1. Refresh the artist's name and picture and save all albums, EPs and singles (paged, up to 500 of each).
2. Import the tracks of the releases that are not complete in the database yet.
3. Recalculate the counts of the artists involved and store the sync time in `property` (`TidalDiscography-<id>`).

- Opening an artist (`GET /api/artist/{id}`, Subsonic `getArtist`/`getMusicDirectory`) moves it to the front of the queue, without delaying the request. Release lists of other artists come next, their tracks last.
- A finished artist is checked again for new releases when opened after 24 hours, or seen in a search after 7 days. Only new or incomplete releases are downloaded.
- Guest artists on imported releases, and "Various Artists", are not queued: following them would crawl the whole catalog.
- Failed steps pause the worker for 30 s and are tried 3 times. The queue is in memory: after a restart, unfinished artists resume when they are next seen or opened.
- `[Tidal] SyncDiscography = false` turns it off.

### Lyrics

`LyricsPriority` (default `.lrc,.txt,embedded,tidal`) has a `tidal` source that calls `/v1/tracks/{id}/lyrics` when a client asks for the lyrics of a Tidal track (Subsonic `getLyricsBySongId`, used by Feishin, and `getLyrics`). Time-synced lyrics are preferred; plain text is the fallback. If you set `LyricsPriority` yourself, include `tidal` in it.

Results are cached in memory for 24 hours, and "no lyrics" for one hour. Nothing is written to the database, so the `/app` player, which only reads embedded lyrics, does not show them.
