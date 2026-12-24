# FinRelay — Implementation Plan

This document outlines the architecture, language evaluation, data model, API contracts, dashboard design, and phased implementation roadmap for **FinRelay**, a multi-user Jellyfin-to-Stremio addon bridge built to work seamlessly with **AIOStreams** and standalone Stremio clients.

---

## 1. Problem Statement & Lessons from `stremio-jellyfin-bridge`

We reviewed the reference fork (`stremio-jellyfin-bridge`) to identify useful Jellyfin/Stremio integration lessons as well as gaps that FinRelay must solve from the ground up.

### What Worked Well in the Reference Project (Keep / Adapt)
- **Strict ID & Episode Verification:** When querying Jellyfin by `AnyProviderIdEquals`, double-checking the returned `ProviderIds` and exact `ParentIndexNumber` (season) + `IndexNumber` (episode) prevents mismatched streams.
- **Image Header Sanitization:** Jellyfin can return `Content-Disposition: attachment` on image endpoints, which breaks poster/backdrop rendering in Stremio clients. Stripping that header fixes inline rendering.
- **Subtitle Language Normalization:** Mapping Jellyfin subtitle metadata (`Language`, `DisplayLanguage`, `Title`) to 3-letter ISO-639-2 codes (`eng`, `spa`, `fre`, etc.) ensures Stremio displays tracks properly.
- **Optional Catalog Visibility:** Allowing users to hide Jellyfin Discover/Home catalog rows while keeping stream/search lookup active is great for AIOStreams users who already use Cinemeta/TMDB catalogs.

### Key Limitations Solved by FinRelay
| Area | `stremio-jellyfin-bridge` | FinRelay Design |
| :--- | :--- | :--- |
| **Users & Auth** | Single global `JELLYFIN_API_KEY` + one username in `.env` | Multi-user; per-user Jellyfin login (`AuthenticateByName`), per-user `AccessToken` + unique `DeviceId` |
| **Manifests** | Single static `/manifest.json` | Per-user opaque manifest URLs (`/{manifestToken}/manifest.json`), rotatable/revocable |
| **Playback Logging** | No session reporting; shares one API key | Active Jellyfin session reporting (`Playing` / `Progress` / `Stopped`) per user in Proxied Mode; per-user token + device identity in Direct Mode |
| **Delivery Modes** | Mixed (proxied images, direct streams/subs with leaked `api_key`) | Explicit per-user **Proxied** vs. **Direct** mode; zero credential leakage in Proxied Mode |
| **Proxy Security** | Open `?url=` proxy (SSRF risk + API key in query) | Typed, SSRF-safe proxy routes (`/proxy/stream/...`, `/proxy/image/...`, `/proxy/subtitles/...`) |
| **Media Sources** | Hardcoded `MediaSources[0]`, bare stream titles | Emits **all** `MediaSources` with rich resolution/codec/HDR/audio/size metadata & `behaviorHints` for AIOStreams |
| **ID Support** | `jf:` and `tt` only | `jf:`, `tt`, `tmdb:`, and `tvdb:` |
| **Networking** | `network_mode: host` + `local-ip.medicmobile.org` HTTPS hack | Standard Docker bridge network alongside AIOStreams; separate internal vs. public base URLs |
| **Management** | Manual `.env` edits + container restarts | Dedicated Admin Dashboard on a separate port (`7001`) backed by SQLite |
| **Stremio Protocol** | Patched `stremio-addon-sdk` via `patch-package` | Native lightweight HTTP router implementing the Stremio protocol directly (zero patches) |

---

## 2. Language & Stack Exploration

We evaluated **Go**, **Node.js (TypeScript)**, and **Python** against FinRelay's actual workload: concurrent HTTP media streaming/Range proxying, stateful playback session tracking, dual-port HTTP serving, low-overhead Docker deployment next to AIOStreams, an embedded admin UI, and future transcoding readiness.

### Comparison Matrix

| Criterion | **Go (Recommended)** | **Node.js (TypeScript)** | **Python (FastAPI / aiohttp)** |
| :--- | :--- | :--- | :--- |
| **Video Streaming & Range Proxy** | **Excellent.** Stdlib `net/http` + `io.Copy` handles many concurrent 4K Range streams with ~15–30 MB RAM and deterministic `context.Context` disconnect cancellation. | **Good, with caveats.** Stream backpressure & aborted socket cleanup require careful handling; higher baseline RAM (~80–150 MB). | **Fair.** Higher CPU per MB/s in async Python streaming; subtler disconnect/backpressure behavior under heavy seeking. |
| **Dual-Port Server** | **Trivial.** Two `http.Server` instances sharing one core service layer + clean graceful shutdown. | **Easy.** Two HTTP servers in one process. | **Moderate.** Requires running two ASGI server instances in one event loop or two processes. |
| **Admin Dashboard Packaging** | **Excellent.** `go:embed` bundles UI assets into a single static binary. | **Good.** Same language as JS frontends; ships full `node_modules`. | **Good.** Templates or static files bundled in image. |
| **Docker Image Footprint** | **Tiny (~15–30 MB)** static binary on Alpine/Distroless. | **Medium (~150–250 MB)** Node runtime + deps. | **Medium (~120–220 MB)** Python runtime + deps. |
| **SQLite & Persistence** | **Excellent.** Pure-Go `modernc.org/sqlite` (no CGO needed) or `mattn/go-sqlite3`. | **Good.** `better-sqlite3` (native addon) or `node:sqlite`. | **Excellent.** Built-in `sqlite3` / `aiosqlite`. |
| **Future: Jellyfin HLS Proxy** | **Excellent.** Fast streaming playlist rewriting + goroutine-safe active encoding cleanup on disconnect. | **Good.** Works well with stream transforms. | **Good.** Works, slightly higher overhead per segment. |
| **Future: Local FFmpeg Transcoding** | **Excellent.** `os/exec.CommandContext` + OS process group cleanup + low-overhead stdout/segment piping. | **Good.** `child_process` works; slightly noisier process lifecycle handling. | **Good.** `asyncio.create_subprocess_exec` works well. |
| **Maintenance / Ecosystem Stability** | **Very High.** Stdlib covers HTTP, crypto, JSON, templates, TLS; very few external dependencies. | **Moderate.** Higher dependency churn across npm packages. | **Moderate.** Virtualenvs/packaging + async ecosystem churn. |

### Recommendation
**Go (1.23+)** is the recommended language for FinRelay:
- FinRelay spends most of its runtime doing **network I/O, Range-request proxying, header manipulation, and concurrent connection lifecycle tracking** — Go's exact sweet spot.
- Running alongside AIOStreams and Jellyfin on a home server/NAS benefits from Go's minimal memory footprint and single-binary Docker image.
- **Dashboard UI:** Server-rendered Go `html/template` + **HTMX** + clean minimal CSS (embedded via `go:embed`). This keeps the entire codebase single-language (Go only), eliminates Node build stages, stays fast and interactive, and is easy for both humans and AI agents to maintain. *(If a richer SPA is preferred later, swapping the embedded static assets to Vite/React requires zero backend API changes because the Admin UI will sit on top of clean Admin endpoints.)*

*(Runner-up if you prefer TypeScript end-to-end: Node.js 22+ with Fastify + TypeScript + SQLite, implementing the Stremio endpoints directly without `stremio-addon-sdk`.)*

---

## 3. System Architecture & Traffic Flows

### 3.1 Dual-Port Architecture

```
                         ┌────────────────────────────────────────────────────┐
                         │                FINRELAY CONTAINER                  │
                         │                                                    │
  AIOStreams / Stremio ──┼──► Delivery Server (:7000)                         │
  (Docker net / Proxy)   │      ├── /{token}/manifest.json                    │
                         │      ├── /{token}/catalog|meta|stream|subtitles    │
                         │      ├── /{token}/proxy/stream|subtitles|image     │
                         │      └── /health                                   │
                         │                   │                                │
                         │                   ▼                                │
                         │         Core Domain Services                       │
                         │   (Jellyfin Client, Resolver, Playback Tracker,    │
                         │    Crypto, Cache, SQLite Store)                    │
                         │                   ▲                                │
                         │                   │                                │
  Admin Browser ─────────┼──► Dashboard Server (:7001)                        │
  (LAN / VPN / Auth)     │      ├── Web UI (Setup, Users, Servers, Sessions)  │
                         │      └── /api/* (Admin REST API)                   │
                         └───────────────────┬────────────────────────────────┘
                                             │ (Per-User Jellyfin Token + DeviceId)
                                             ▼
                                     ┌───────────────┐
                                     │   Jellyfin    │
                                     │   (:8096)     │
                                     └───────────────┘
```

### 3.2 Delivery Modes

#### Mode A — Proxied Mode (Full Bridge + Playback Logging)
```
AIOStreams ──(manifest, catalog, meta, stream, subs)──► FinRelay (:7000) ──► Jellyfin
AIOStreams ──(video stream, subtitles, artwork)───────► FinRelay (:7000) ──► Jellyfin
                                                               │
                                                               └──(Playing / Progress / Stopped)──► Jellyfin
```
- All returned URLs (`stream.url`, `subtitle.url`, `meta.poster`, `meta.background`) point to FinRelay's own `/proxy/...` routes.
- Jellyfin's address and the user's Jellyfin `AccessToken` are **never** exposed in URLs.
- FinRelay observes media streaming in real time and reports playback sessions to Jellyfin under that user's account.

#### Mode B — Direct / Non-Proxied Mode (Discovery Only)
```
AIOStreams ──(manifest, catalog, meta, stream list, sub list)──► FinRelay (:7000) ──► Jellyfin
AIOStreams ──(video stream, subtitles, artwork)─────────────────────────────────────► Jellyfin
```
- FinRelay queries Jellyfin using the user's credentials to resolve items, media sources, and subtitle tracks.
- Returned `stream.url`, `subtitle.url`, and image URLs point directly to Jellyfin (using the server's configured **Server URL**, HTTP or HTTPS) authenticated with that user's per-user `AccessToken` + `DeviceId`.
- Zero media bandwidth passes through FinRelay.

### 3.3 Internal vs. External URL Handling (Critical for AIOStreams)
Because AIOStreams can either **proxy streams itself** (e.g., via StremThru / MediaFlow / built-in proxy inside Docker) OR **pass URLs directly to Stremio clients**, FinRelay models URLs explicitly:

| Setting | Scope | Purpose | Example |
| :--- | :--- | :--- | :--- |
| `jellyfin_servers.url` | Jellyfin Server | Single server URL (HTTP or HTTPS) used by FinRelay for API/proxy calls and by **Direct Mode** links handed to clients | `http://jellyfin:8096` or `https://jf.example.com` |
| `default_delivery_base_url` | Global Setting (optional) | Used for Manifest URLs and `/proxy/...` links. Defaults to deriving proxy links from `X-Forwarded-Proto` / `Host` if unset (and `http://<hostname>:<deliveryPort>` in Dashboard, matching `hostname:` in Compose). | `http://finrelay:7000` or `https://finrelay.example.com` |

Deriving the default base URL from the incoming request (`X-Forwarded-Proto` / `Host`) when `delivery_base_url` is empty means Docker-internal AIOStreams calls (`http://finrelay:7000/{token}/stream/...`) automatically receive `http://finrelay:7000/{token}/proxy/...` URLs out of the box, while still allowing explicit overrides!

---

## 4. Data Model & Security Design

### 4.1 SQLite Schema (`/data/finrelay.db`, WAL mode)

1. **`admin_accounts`**
   - `id`, `username` (unique), `password_hash` (`argon2id`), `created_at`, `updated_at`
2. **`admin_sessions`**
   - `token_hash` (SHA-256 of cookie token), `admin_id`, `expires_at`, `created_at`
3. **`jellyfin_servers`**
   - `id`, `name`, `url`, `is_default`, `created_at`, `updated_at`
   - *(Supporting a `jellyfin_servers` table from day one costs almost nothing and naturally supports multiple Jellyfin servers later.)*
4. **`users`** (FinRelay User ↔ Jellyfin Account ↔ Manifest Mapping)
   - `id` (UUID)
   - `server_id` (FK -> `jellyfin_servers.id`)
   - `display_name` (friendly label in dashboard & manifest)
   - `jellyfin_username`
   - `jellyfin_user_id` (UUID returned by Jellyfin)
   - `jellyfin_access_token_enc` (AES-256-GCM encrypted `AccessToken`)
   - `jellyfin_device_id` (deterministic unique ID, e.g. `finrelay-<user-uuid>`)
   - `auth_status` (`active`, `expired`, `error`)
   - `manifest_token_enc` (encrypted raw manifest token so admin can view/copy the install URL, or stored alongside `manifest_token_hash` SHA-256 for constant-time indexed lookup on every delivery request!)
   - `manifest_token_hash` (unique indexed SHA-256 hex digest for fast delivery lookup)
   - `direct_manifest_token_enc` / `direct_manifest_token_hash` (unique indexed token auto-generated for every user and backfilled on startup, bound strictly to **Direct Mode**, independently rotatable, blocked from `/proxy/*`, and returning `.direct` / `(Direct)` manifest identity so AIOStreams Variants can install **Manifest Proxied** and **Manifest Direct** side by side)
   - `delivery_mode` (`proxied` | `direct`)
   - `delivery_base_url_override` (nullable — override for this user if needed)
   - `direct_jellyfin_url_override` (nullable — override Direct Mode Jellyfin URL for this user)
   - `show_catalog` (boolean — show Movies/Series rows on Stremio Discover/Home)
   - `enable_search` (boolean — allow catalog search)
   - `enable_subtitles` (boolean — expose Jellyfin subtitles resource)
   - `enable_images` (boolean — default `true`; serving images to HTTPS clients requires the server behind an SSL certificate / HTTPS; disabling omits poster/logo/background/thumbnail URLs so item pages can fall back to AIOStreams' metadata provider)
   - `allowed_library_ids` (JSON array of Jellyfin library/parent IDs; empty = all libraries the Jellyfin user has access to)
   - `stream_name_prefix` (optional label shown on stream results, e.g. `FinRelay`)
   - `enabled` (boolean — pause/disable a user's manifest without deleting them)
   - `last_seen_at`, `created_at`, `updated_at`
5. **`app_settings`**
   - Key-value settings (default delivery mode, default delivery base URL, playback heartbeat interval, session stop grace seconds, log level).

### 4.2 Credential & Token Security
- **Master Key (`FINRELAY_SECRET_KEY`):**
  - 32-byte key (hex or base64). If not provided via environment variable, FinRelay generates one cryptographically on first boot and saves it to `${FINRELAY_DATA_DIR}/master.key` with `0600` permissions.
- **Jellyfin Login Flow (Zero Password Storage):**
  1. Admin enters Jellyfin username + password in the Dashboard's "Add User" or "Re-authenticate" form.
  2. FinRelay sends `POST {url}/Users/AuthenticateByName` with `Authorization: MediaBrowser Client="FinRelay", Device="FinRelay", DeviceId="<jellyfin_device_id>", Version="<version>"`.
  3. Jellyfin returns `AccessToken` and `User.Id`.
  4. FinRelay discards the password immediately, encrypts `AccessToken` with AES-256-GCM, and saves it to SQLite.
  5. Note: Jellyfin `AccessToken`s remain valid indefinitely until explicitly revoked or the device is deleted in Jellyfin. If Jellyfin ever responds `401 Unauthorized`, FinRelay marks `auth_status = 'expired'` and shows a clear warning badge + "Re-authenticate" button in the dashboard.
- **Manifest Token Rotation:**
  - Each user gets a 32-byte URL-safe random token (`base64url`).
  - Rotating the token updates `manifest_token_hash` & `manifest_token_enc`, immediately invalidating the previous manifest URL.

---

## 5. Delivery Server & Stremio Protocol Design (Port `7000`)

All routes under `/{token}/...` pass through a lightweight middleware that:
1. Hashes `{token}` with SHA-256 and looks up the enabled `user` + `server` (with a short in-memory cache invalidated on admin edits).
2. Returns `404 Not Found` for unknown or disabled tokens (without revealing whether a token exists).
3. Sets CORS headers (`Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: GET, HEAD, OPTIONS`).

### 5.1 Stremio Endpoints

1. **`GET /{token}/manifest.json`**
   - Dynamically tailored to the user's configuration:
     - `id`: `org.finrelay.user.<short-user-id>` (unique per user so Stremio/AIOStreams treats each user's addon cleanly)
     - `name`: Jellyfin server name only (e.g., `JellyFlix`) — falls back to stream prefix / `FinRelay` if empty.
     - `types`: `["movie", "series"]`
     - `idPrefixes`: `["jf:", "tt", "tmdb:", "tvdb:"]`
     - `resources`: `["catalog", "meta", "stream"]` + `"subtitles"` if `enable_subtitles` is true
     - `catalogs`: one catalog per accessible Jellyfin `movies` / `tvshows` library view (`id: "finrelay-lib-<viewId>"`, `name: "<viewName>"`, with legacy `finrelay-movies`/`finrelay-series` fallback if views fail to load). If `show_catalog` is false and `enable_search` is true, `search` is marked `isRequired: true` so Stremio hides Discover rows while keeping Search working.

2. **`GET /{token}/catalog/{type}/{id}.json` & `GET /{token}/catalog/{type}/{id}/{extra}.json`**
   - Parses Stremio's `extra` path segment (`search=...&skip=...`).
   - Queries `GET /Users/{jellyfinUserId}/Items` with `IncludeItemTypes` (`Movie` or `Series`), `Recursive=true`, `StartIndex=skip`, `Limit=100`, and `SearchTerm`. Library access is derived strictly from the user's Jellyfin account permissions.
   - Maps items to Stremio `MetaPreview` objects (`id: "jf:<itemId>"`, `poster`, `logo`, `releaseInfo`, `description`, `genres`).
   - Image URLs use `/proxy/image/...` in Proxied Mode or direct Jellyfin URLs in Direct Mode.

3. **`GET /{token}/meta/{type}/{id}.json`**
   - Handles `jf:<itemId>` (and optionally resolves `tt`/`tmdb:`/`tvdb:` if requested).
   - Fetches item details (`Overview`, `Genres`, `ProductionYear`, `PremiereDate`, `CommunityRating`, `RunTimeTicks`, `People`, `ProviderIds`).
   - For `series`, fetches all episodes (`GET /Shows/{seriesId}/Episodes?UserId={userId}&Fields=Overview,PremiereDate`) and populates `meta.videos` with `id: "jf:<episodeId>"`, `season`, `episode`, `title`, `overview`, `released`, and `thumbnail`.

4. **`GET /{token}/stream/{type}/{id}.json`**
   - **ID Resolution Pipeline:**
     - `jf:<itemId>` -> direct item ID.
     - Because stock Jellyfin ignores Emby's `AnyProviderIdEquals` query parameter on `/Items`, FinRelay builds a lightweight per-user paginated `Fields=ProviderIds` index (`imdb:`, `tmdb:`, `tvdb:`) cached with a short TTL (plus a 30s miss-refresh grace). `FindItemByProviderID` still tries `AnyProviderIdEquals` first as a fast path for compatible servers/plugins and falls back to the index.
     - For series episodes, strictly match `ParentIndexNumber == season && IndexNumber == episode` (falling back to `/Shows/{seriesId}/Episodes?Season={season}`).
     - Cache resolved `(userId, externalId) -> jellyfinItemId` with a short TTL (e.g., 5 minutes) to keep repeated AIOStreams queries fast.
   - **PlaybackInfo & Stream Generation:**
     - Calls `POST /Items/{itemId}/PlaybackInfo` (or `GET /Users/{userId}/Items/{itemId}?Fields=MediaSources`) using the user's Jellyfin token to get all `MediaSources` and a `PlaySessionId`.
     - Iterates over **every** `MediaSource` (supporting multi-version movies/episodes like 4K + 1080p).
     - Extracts rich metadata from `MediaSource` and `MediaStreams`:
       - Resolution (`2160p`, `1080p`, `720p`, etc.)
       - Video codec (`HEVC`, `AV1`, `H.264`, etc.) & HDR type (`DV`, `HDR10+`, `HDR10`, `HLG`, `SDR`)
       - Audio codec & layout (`TrueHD Atmos 7.1`, `DTS-HD MA 5.1`, `EAC3 5.1`, `AAC 2.0`)
       - Container (`MKV`, `MP4`), file size (`Size`), filename (`Path` basename)
     - Builds AIOStreams-friendly Stremio stream object:
       - `name`: e.g. `FinRelay\n2160p DV`
       - `description`: formatted filename, codec/audio tags, size, mode indicator
       - `url`:
         - **Proxied:** `{deliveryBase}/{token}/proxy/stream/{itemId}/{mediaSourceId}`
         - **Direct:** `{jellyfinDirectBase}/Videos/{itemId}/stream?static=true&mediaSourceId={mediaSourceId}&api_key={userAccessToken}&DeviceId={deviceId}&PlaySessionId={playSessionId}`
       - `behaviorHints`:
         - `filename`: exact basename (critical for AIOStreams regex/PTT parsing!)
         - `videoSize`: integer byte size (critical for AIOStreams size filters/sorting!)
         - `bingeGroup`: `finrelay-<userId>-<seriesOrItemId>-<quality>`
         - `notWebReady`: `true` for MKV/non-MP4 direct play containers

5. **`GET /{token}/subtitles/{type}/{id}.json`**
   - Resolves `itemId` using the same shared resolver.
   - Inspects `MediaSources[*].MediaStreams` where `Type == "Subtitle"`.
   - Filters text-based subtitle codecs Stremio supports (`srt`, `subrip`, `vtt`, `webvtt`, `ass`, `ssa`, `sub`).
   - Normalizes language to ISO-639-2 (3-letter code) + preserves forced/SDH labels in the subtitle ID/display label.
   - Returns:
     - **Proxied:** `{deliveryBase}/{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{streamIndex}.{ext}`
     - **Direct:** `{jellyfinDirectBase}/Videos/{itemId}/{mediaSourceId}/Subtitles/{streamIndex}/0/Stream.{ext}?api_key={userAccessToken}`

### 5.2 Proxied Delivery Endpoints (Zero SSRF)

All proxy endpoints validate that path params contain only safe characters (UUID/alphanumeric/integers) and build the upstream URL solely from the user's configured Jellyfin server `url`:

1. **`GET|HEAD /{token}/proxy/stream/{itemId}/{mediaSourceId}`**
   - Upstream: `{url}/Videos/{itemId}/stream?static=true&mediaSourceId={mediaSourceId}` with `Authorization: MediaBrowser ...` header.
   - Forwards `Range`, `If-Range`, `If-Modified-Since`, `If-None-Match`.
   - Copies status code (`200`/`206`/`416`), `Content-Type`, `Content-Length`, `Content-Range`, `Accept-Ranges`, `ETag`, `Last-Modified`.
   - Streams response body directly with `io.CopyBuffer` (e.g., 64 KB buffer) tied to `req.Context()`.
   - Hooks into the **Playback Session Tracker** (for `GET` requests that actually stream video bytes, ignoring tiny initial probe/header-only requests or `HEAD`).

2. **`GET /{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{streamIndex}.{ext}`**
   - Restricts `{ext}` to an allowlist (`srt`, `vtt`).
   - Upstream: `{url}/Videos/{itemId}/{mediaSourceId}/Subtitles/{streamIndex}/0/Stream.{ext}` with per-user auth header.
   - Returns clean `Content-Type` (`text/vtt; charset=utf-8` or `application/x-subrip; charset=utf-8`) + CORS headers.

3. **`GET /{token}/proxy/image/{itemId}/{imageType}`**
   - Restricts `{imageType}` to an allowlist (`Primary`, `Backdrop`, `Logo`, `Thumb`, `Banner`).
   - Optionally forwards safe image sizing query params (`maxWidth`, `maxHeight`, `quality`, `tag`).
   - Upstream: `{url}/Items/{itemId}/Images/{imageType}`.
   - **Strips `Content-Disposition`** header so Stremio displays images inline.
   - Sets `Cache-Control: public, max-age=86400` (or preserves upstream cache headers).

4. **`GET /health`**
   - Returns `{ "status": "ok", "version": "..." }` for Docker healthchecks.

5. **`GET|HEAD /logo.png`**
   - Serves the embedded 256×256 PNG brand icon with `Content-Type: image/png` and `Cache-Control: public, max-age=86400`. `manifest.logo` uses `{deliveryBase}/logo.png` when served over HTTPS, falling back to `https://raw.githubusercontent.com/pradumnk-mahanta/finrelay/main/src/web/static/logo.png` on plain HTTP setups.

### 5.3 AIOStreams Parser & Future Marketplace Preset Compatibility
AIOStreams Marketplace presets (`packages/core/src/presets/` in `Viren070/AIOStreams`) wrap external HTTP Stremio addons regardless of backend language (for example, StremThru and Bitmagnet are written in Go, Comet in Python, and Zilean in C#). FinRelay will follow a stable, deterministic stream formatting contract from Day 1 so it works seamlessly with AIOStreams' **Custom** addon parser today and is straightforward to submit as an official **AIOStreams Marketplace Preset** later:

- **Stable Manifest URL Contract:** `{baseUrl}/{token}/manifest.json` — lets a future `FinRelayPreset` accept either a full Manifest URL or `(FinRelay Base URL + User Manifest Token)` in the AIOStreams UI.
- **Deterministic Stream Fields (`StreamParser`-friendly):**
  - `behaviorHints.filename`: Exact media filename from Jellyfin (primary input for AIOStreams' filename parser).
  - `behaviorHints.videoSize`: Exact byte size from Jellyfin `MediaSource.Size`.
  - `behaviorHints.bingeGroup`: Stable grouping key (`finrelay-<userId>-<seriesOrItemId>-<quality>`).
  - `name`: Prefix + resolution/HDR badge (e.g., `FinRelay\n2160p DV`), keeping library indicators consistent so a future `FinRelayStreamParser` can flag `library: true` reliably.
  - `description`: Structured, line-delimited fields mirroring AIOStreams' StremThru parser conventions (filename, video codec, HDR tags, audio codec & channels, audio languages, subtitle languages, human-readable size, and probed bitrate) so both generic AIOStreams parsing and a dedicated `FinRelayStreamParser` extract probed Jellyfin media info accurately without guessing.

---

## 6. Playback Tracking & Scrobbling Design

Accurately logging playback to each user's Jellyfin account is a central requirement of FinRelay.

### Why Naive Approaches Fail
- Reporting playback inside `/stream/{type}/{id}.json` is **wrong** because Stremio and AIOStreams query `/stream` when browsing, before the user clicks play.
- Calling `Sessions/Playing` and `Sessions/Stopped` on every single HTTP request to `/proxy/stream/...` is also **wrong** because media players routinely send:
  - A `HEAD` request to check size
  - A tiny `Range: bytes=0-65535` probe + an end-of-file probe (`moov` atom / MKV cues)
  - Multiple sequential or overlapping `Range` chunk requests as playback continues or the user seeks.

### FinRelay Playback Session Tracker (Proxied Mode)
FinRelay runs an in-memory **Session Coordinator** keyed by `(userId, itemId, mediaSourceId)`:

1. **Session Activation:**
   - When a `GET` request streams substantial bytes (e.g., > 256 KB transferred or sustained open connection > 2s, skipping pure `HEAD` or tiny metadata probes), the coordinator opens or refreshes an active session for `(userId, itemId, mediaSourceId)`.
   - On new session creation:
     - Fetches item `RunTimeTicks` and `Size` (cached from `PlaybackInfo`) + obtains a fresh `PlaySessionId`.
     - Calls `POST /Sessions/Playing` on Jellyfin with the user's `AccessToken` & `DeviceId`:
       ```json
       {
         "ItemId": "...",
         "MediaSourceId": "...",
         "PlaySessionId": "...",
         "PlayMethod": "DirectStream",
         "CanSeek": true,
         "PositionTicks": 0,
         "IsPaused": false
       }
       ```
2. **Progress Estimation & Heartbeats:**
   - Every ~10 seconds while at least one stream connection is active (or within the grace window), send `POST /Sessions/Playing/Progress`.
   - Position estimation (`PositionTicks`):
     - Track the active byte offset from the latest sequential `Range` request (`offsetBytes / totalBytes * runTimeTicks`) smoothed with wall-clock elapsed time since the last seek, clamped to `[0, runTimeTicks]`.
     - This gives Jellyfin accurate "Now Playing" status, sensible Resume positions, and automatically triggers Jellyfin's built-in "Mark as Played" threshold (typically 90% of `RunTimeTicks`) when the viewer finishes!
3. **Grace-Windowed Stop:**
   - When all HTTP connections for the session close, start a configurable grace timer (default `30s`).
   - If the player reconnects (e.g., buffer refill, seek, or network hiccup) within the grace window, keep the same Jellyfin session alive seamlessly.
   - If no new request arrives before the grace timer expires (or on graceful server shutdown), call `POST /Sessions/Playing/Stopped` with the last estimated `PositionTicks` and clean up the session.
4. **Concurrency Safety:**
   - If the same user starts playing a *different* item, immediately stop their previous session and start the new one.

### Direct Mode Behavior & AIOStreams `watch_state` v2
- In Direct Mode, media bytes bypass FinRelay completely, so FinRelay cannot observe stream start/progress/stop from proxy sockets.
- FinRelay still includes the user's `AccessToken`, `DeviceId`, and `PlaySessionId` in direct Jellyfin stream URLs.
- FinRelay also implements the **AIOStreams Watch State v2 push** resource (`watch_state`, `POST /{token}/watch_state/push/{type}/{id}.json`), handling `start`, `pause`, `stop`, `played`, and `unplayed` with per-user idempotency and two-id-space (`ids` map) resolution. When AIOStreams sends `watch_state` events, both **Direct** and **Proxied** sessions appear live on the FinRelay Overview page and report `Playing` / `Progress` / `Stopped` (and played/unplayed marks) to Jellyfin. If a Proxied session is already active for the same item, `watch_state` upgrades it in place with exact player timestamps instead of double-reporting `Playing`.

---

## 7. Admin Dashboard Design (Port `7001`)

The Dashboard runs on its own HTTP listener (`FINRELAY_ADMIN_PORT`, default `7001`) and is completely unreachable from the Delivery port (`7000`).

### Core Pages & Capabilities
1. **First-Run Setup / Login**
   - On first launch (if `FINRELAY_ADMIN_USER`/`FINRELAY_ADMIN_PASSWORD` env vars weren't set), presents a one-time "Create Admin Account" screen.
   - Standard username/password login with `HttpOnly` session cookie.
2. **Overview / Active Sessions**
   - Service status (delivery port, version, DB health, Jellyfin server connectivity).
   - Live table of currently active proxied playback sessions (User, Title, Estimated Progress %, Elapsed Time, Delivery Mode).
3. **Jellyfin Servers**
   - Add/edit/test Jellyfin server(s):
     - Server Name (e.g., `Home Jellyfin`)
     - Server URL (HTTP or HTTPS, e.g., `http://jellyfin:8096` or `https://jf.example.com`)
     - "Test Connection" button (checks `/System/Info/Public` and shows server name + version).
4. **Users & Manifests (Primary Workflow)**
   - **Add User Modal/Form:**
     - Select Jellyfin Server
     - Display Name
     - Jellyfin Username & Password -> clicking Save authenticates against Jellyfin immediately, verifies credentials, stores encrypted `AccessToken` + `UserId`, discards password, and generates a unique manifest token.
   - **Per-User Configuration:**
     - Delivery Mode toggle: **Proxied** (recommended for full playback logging & hidden credentials) vs. **Direct** (lower FinRelay bandwidth; AIO/client streams straight from Jellyfin).
     - Catalog & Feature toggles: Show in Stremio Discover/Home, Enable Search, Enable Subtitles.
     - Library access is derived automatically from the user's Jellyfin account permissions (no library checkboxes in the Admin UI).
     - Optional URL overrides (Delivery Base URL override / Direct Jellyfin URL override).
     - Enable / Disable user switch.
   - **Manifest URL Helper (Copy-Ready):**
     - Shows both:
       - **Docker / AIOStreams Internal Manifest URL:** `http://finrelay:7000/{token}/manifest.json`
       - **Configured Public Manifest URL** (if `delivery_base_url` is set)
     - One-click **Copy URL** button, **Rotate Token** button (with confirmation), and **Re-authenticate Jellyfin** button (if token was revoked).
   - **Built-In Lookup Tester:**
     - Enter an IMDb ID (`tt0133093` or `tt0903747:1:1`) and click "Test Stream Resolution" to preview the exact Stremio JSON streams & subtitles that AIOStreams will receive for that user!
5. **Global Settings**
   - Default Delivery Mode, Default Public Delivery Base URL, Playback heartbeat interval, Stop grace period.

---

## 8. Future Transcoding Readiness

Although v1 focuses on Direct Play / Direct Stream, the codebase will include clean architectural boundaries so transcoding can be added without refactoring the core:

1. **Strategy Interface (`StreamStrategy`):**
   - `DirectPlayStrategy` (v1: proxied or direct raw `/Videos/{id}/stream?static=true`)
   - Future `JellyfinHLSStrategy`: requests Jellyfin's `/Videos/{id}/master.m3u8` with target codec/bitrate profiles; when in Proxied Mode, uses an **HLS Playlist Rewriter** to rewrite variant playlists and `.ts`/`.m4s` segment URIs through FinRelay's `/proxy/hls/...` route (so Jellyfin credentials stay hidden) and calls `DELETE /Videos/ActiveEncodings?deviceId=...&playSessionId=...` when the playback session stops.
   - Future `LocalFFmpegStrategy` (optional): wraps `ffmpeg` via `exec.CommandContext` with hardware acceleration flags (VAAPI/NVENC/QSV) and bounded worker concurrency.
2. **Per-User Playback Profile Field:**
   - The `users` table and stream generator are structured to easily add per-user profile flags later (e.g., `allow_transcode`, `max_bitrate_bps`, `prefer_codec`) without breaking existing manifests.

---

## 9. Proposed Repository Layout (Go)

```text
finrelay/
├── main.go                         # Entrypoint: config, DB, dual HTTP servers, graceful shutdown
├── src/
│   ├── config/                     # Env var parsing & validation
│   ├── crypto/                     # AES-256-GCM encryption, master key mgmt, SHA-256 hashing
│   ├── store/                      # SQLite connection, migrations, repositories (servers, users, admin)
│   │   └── migrations/             # Embedded SQL migration files
│   ├── jellyfin/                   # Per-user Jellyfin API client, models, auth, media parser
│   ├── resolver/                   # Provider ID resolution (jf:, tt, tmdb:, tvdb:) + TTL cache
│   ├── stremio/                    # Stremio protocol types & handlers (manifest, catalog, meta, stream, subs)
│   ├── proxy/                      # Zero-SSRF streaming proxy (video Range, subtitles, images)
│   ├── playback/                   # Proxied playback session coordinator & Jellyfin scrobbler
│   ├── server/
│   │   ├── delivery.go             # Delivery HTTP router (:7000)
│   │   └── admin.go                # Admin HTTP router (:7001) + auth middleware
│   └── web/                        # Embedded Admin Dashboard (templates, HTMX, CSS/JS)
├── Dockerfile                      # Multi-stage static Go build
├── docker-compose.yml              # Example deployment (with AIOStreams shared network example)
├── .env.example                    # Documented environment variables
├── PROJECT.md
├── AGENTS.md
├── IMPLEMENTATION_PLAN.md
└── README.md
```

---

## 10. Phased Implementation Roadmap

### Phase 0 — Foundation & Bootstrap
- Initialize Go module (`go.mod`), project directory layout, structured logging (`log/slog`).
- Implement `src/config` (env parsing, defaults, validation).
- Implement `src/crypto` (master key loading/generation, AES-256-GCM encrypt/decrypt, token generation & SHA-256 hashing, `argon2id` admin password hashing).
- Implement `src/store` with SQLite (WAL mode, foreign keys) and embedded initial schema migrations.
- Add `Dockerfile`, `docker-compose.yml`, `.env.example`, and unit tests for config, crypto, and store.

### Phase 1 — Jellyfin Per-User Client & ID Resolver
- Implement `src/jellyfin`:
  - `GetPublicSystemInfo` (server connectivity test)
  - `AuthenticateByName` (per-user login with custom `MediaBrowser` auth header & `DeviceId`)
  - `GetUserViews` (list user's libraries)
  - `GetItems` (catalog listing, search, pagination, library filtering)
  - `GetItem` & `GetEpisodes` (metadata + series episode mapping)
  - `FindItemByProviderID` (strict `Imdb`, `Tmdb`, `Tvdb` matching + episode season/number matching)
  - `GetPlaybackInfo` (all `MediaSources`, `MediaStreams`, `PlaySessionId`)
  - `ReportPlaybackStart`, `ReportPlaybackProgress`, `ReportPlaybackStopped`
- Implement `src/resolver` with short-TTL per-user resolution cache.
- Build a comprehensive mock Jellyfin `httptest` server and unit tests covering all client/resolver paths and 401 handling.

### Phase 2 — Stremio Delivery Server (Port `7000`)
- Implement `src/stremio` + `src/server/delivery.go`:
  - Manifest token auth middleware + CORS middleware.
  - `manifest.json` (dynamic per-user manifest).
  - `catalog` handler (movies/series, search, `skip`, `show_catalog` toggle, library scope).
  - `meta` handler (movies/series + episodes).
  - `stream` handler (multi-`MediaSource`, rich AIOStreams metadata & `behaviorHints`, switching cleanly between Proxied URLs and Direct URLs).
  - `subtitles` handler (embedded & sidecar text tracks, ISO-639-2 mapping, Proxied vs. Direct URLs).
  - `/health` endpoint.
- Add multi-user isolation tests (verifying User A and User B get independent manifests, libraries, and URLs).

### Phase 3 — Zero-SSRF Proxy & Playback Session Tracking
- Implement `src/proxy`:
  - Video stream proxy (`GET`/`HEAD`, full `Range`/`206` support, zero-copy streaming, immediate upstream cancellation on client disconnect).
  - Subtitle proxy (allowlisted extensions, proper MIME types & CORS).
  - Image proxy (allowlisted image types, `Content-Disposition` stripping, caching).
- Implement `src/playback`:
  - Session coordinator coalescing concurrent `Range` requests per `(user, item, mediaSource)`.
  - Accurate `Playing` / periodic `Progress` / grace-windowed `Stopped` reporting to Jellyfin.
  - Graceful shutdown hook to send `Stopped` for any active sessions before exit.
- Add integration tests for Range requests, mid-stream disconnects, header stripping, and session lifecycle coalescing.

### Phase 4 — Admin Dashboard (Port `7001`)
- Implement `src/server/admin.go` + `src/web` (embedded HTMX + clean CSS):
  - First-run admin setup & cookie-authenticated login/logout.
  - Jellyfin Server CRUD + connection test.
  - User & Manifest CRUD (Jellyfin credential authentication flow, re-auth flow, token rotation, enable/disable, delivery mode switch, catalog/library settings).
  - Copy-ready Manifest URLs (Docker-internal for AIOStreams + optional public URL).
  - Built-in Stream/Subtitle Lookup Tester per user.
  - Live Active Playback Sessions page & Global Settings page.
- Add tests verifying strict port isolation (admin routes rejected on delivery server and vice versa) and admin auth enforcement.

### Phase 5 — AIOStreams Integration, Hardening & Release Polish
- End-to-end validation with Docker Compose alongside AIOStreams (testing both Proxied and Direct modes, AIOStreams stream parsing/filtering/sorting, and Jellyfin Dashboard "Now Playing" + Watch History per user).
- Add rate limiting / basic hardening on Admin login, clean error pages, and structured request logging with strict secret redaction.
- Finalize `README.md` with Docker Compose examples for AIOStreams shared-network setups, troubleshooting tips, and reverse proxy notes.

### Phase 6 — Future Enhancements (Post-v1 Backlog)
- **AIOStreams Marketplace Preset:** Contribute a `finrelay.ts` preset (`FinRelayPreset` + `FinRelayStreamParser`) to `Viren070/AIOStreams` leveraging FinRelay's deterministic stream format and `{baseUrl}/{token}/manifest.json` URL contract so self-hosters can configure FinRelay directly from the AIOStreams Marketplace UI.
- **Jellyfin-Delegated HLS Transcoding:** Opt-in per-user transcoding stream option with HLS playlist URL rewriting in Proxied Mode and `ActiveEncodings` cleanup on stop.
- **Optional Local Remuxing / Transcoding:** Clean FFmpeg worker integration if ever needed outside Jellyfin.
- **Optional Redirect-Beacon Mode:** Lightweight `302` redirect option for Direct Mode users who want stream-start detection without proxying video bytes.
- **Standalone Local Subtitles:** Optional IMDb-matched local subtitle folder support (inspired by `stremio-jellyfin-bridge`).
- **Prometheus Metrics / Webhook Notifications:** Optional observability for self-hosters.

---

## 11. Decisions to Confirm Before Phase 0 Implementation

Before writing application code, confirm (or adjust) these defaults:
1. **Language:** Proceed with **Go** as recommended (or switch to **Node.js / TypeScript**)?
2. **Dashboard UI:** **Embedded Go `html/template` + HTMX** (single-language build, zero Node toolchain) vs. **embedded Vite + React/TypeScript SPA**?
3. **Jellyfin Servers:** Keep multi-server capability in the schema (defaulting to a simple single-server UX in the dashboard)? *(Recommended: yes — clean UX now, zero schema migration later.)*
4. **Direct Mode Tracking:** Keep Direct Mode as pure direct Jellyfin URLs in v1, and reserve the optional `302` redirect-beacon idea for Phase 6? *(Recommended: yes.)*
