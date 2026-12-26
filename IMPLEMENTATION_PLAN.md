# FinRelay — Implementation Plan & As-Built Record

This document records the architecture, language evaluation, data model, API contracts, dashboard design, phased completion status, and every variation made relative to the initial blueprint for **FinRelay** — a multi-user Jellyfin-to-Stremio addon bridge built to work seamlessly with **AIOStreams** and standalone Stremio clients.

> **Current Status (v`0.1.0`):** **Phases 0–5 are complete and tested** (all 9 Go test packages passing, multi-arch Docker/GHCR pipeline configured with automatic patch versioning via `VERSION`). Only **Phase 6 (Post-v1 Backlog)** remains open. See [Section 10](#10-phased-implementation-status) for completion details and [Section 11](#11-variations-from-original-plan) for the complete log of deviations from the original design.

---

## 1. Problem Statement & Lessons from `stremio-jellyfin-bridge`

We reviewed the reference fork (`stremio-jellyfin-bridge`) to identify useful Jellyfin/Stremio integration lessons as well as gaps that FinRelay solves from the ground up.

### What Worked Well in the Reference Project (Kept / Adapted)
- **Strict ID & Episode Verification:** Double-checking returned `ProviderIds` and exact `ParentIndexNumber` (season) + `IndexNumber` (episode) prevents mismatched streams.
- **Image Header Sanitization:** Jellyfin returns `Content-Disposition: attachment` on image endpoints, which can interfere with inline rendering in Stremio clients. FinRelay strips `Content-Disposition` on proxied images and subtitles.
- **Subtitle Language Normalization:** Mapping Jellyfin subtitle metadata (`Language`, `DisplayLanguage`, `Title`) to 3-letter ISO-639-2 codes (`eng`, `spa`, `fre`, etc.) ensures Stremio displays tracks properly.
- **Optional Catalog Visibility:** Allowing users to hide Jellyfin Discover/Home catalog rows while keeping stream/search lookup active works cleanly for AIOStreams users relying on Cinemeta/TMDB/AIOMetadata catalogs.

### Key Limitations Solved by FinRelay
| Area | `stremio-jellyfin-bridge` | FinRelay (As Built) |
| :--- | :--- | :--- |
| **Users & Auth** | Single global `JELLYFIN_API_KEY` + one username in `.env` | Multi-user; per-user Jellyfin login (`AuthenticateByName`), encrypted per-user `AccessToken` + unique `DeviceId` |
| **Manifests** | Single static `/manifest.json` | Two opaque, rotatable manifest tokens **per user**: **Manifest Proxied** and **Manifest Direct** |
| **Playback Logging** | No session reporting; shares one API key | Active Jellyfin session reporting (`Playing` / `Progress` / `Stopped`) via Range-coalesced proxy tracking **and** AIOStreams `watch_state` v2 push events |
| **Delivery Modes** | Mixed (proxied images, direct streams/subs with leaked `api_key`) | Strictly token-bound **Proxied** vs. **Direct** manifests; zero credential leakage on Proxied tokens and `/proxy/*` blocked (`404`) on Direct tokens |
| **Proxy Security** | Open `?url=` proxy (SSRF risk + API key in query) | Typed, SSRF-safe proxy routes (`/proxy/stream/...`, `/proxy/image/...`, `/proxy/subtitles/...`) |
| **Media Sources** | Hardcoded `MediaSources[0]`, bare stream titles | Emits **all** `MediaSources` with probed resolution/bit-depth/codec/HDR/audio/duration/size metadata & AIOStreams `StreamParser`-friendly `behaviorHints` |
| **ID Support** | `jf:` and `tt` only | `jf:`, `tt`, `tmdb:`, and `tvdb:` backed by a per-user `ProviderIds` index (works on stock Jellyfin) |
| **Networking** | `network_mode: host` + `local-ip.medicmobile.org` HTTPS hack | Standard Docker bridge network alongside AIOStreams; single Jellyfin Server URL + global **Delivery URL** |
| **Management** | Manual `.env` edits + container restarts | Isolated Admin Dashboard on port `7001` backed by SQLite (WAL mode) |
| **Stremio Protocol** | Patched `stremio-addon-sdk` via `patch-package` | Native lightweight `net/http` handlers implementing the Stremio protocol directly (zero patches) |

---

## 2. Language & Stack Evaluation (Finalized)

We evaluated **Go**, **Node.js (TypeScript)**, and **Python** against FinRelay's workload: concurrent HTTP media streaming/Range proxying, stateful playback session tracking, dual-port HTTP serving, low-overhead Docker deployment next to AIOStreams, an embedded admin UI, and future transcoding readiness.

| Criterion | **Go (Selected)** | **Node.js (TypeScript)** | **Python (FastAPI / aiohttp)** |
| :--- | :--- | :--- | :--- |
| **Video Streaming & Range Proxy** | **Excellent.** Stdlib `net/http` + `io.CopyBuffer` (64 KiB buffer) handles concurrent 4K Range streams with constant memory and deterministic `context.Context` cancellation. | **Good, with caveats.** Stream backpressure & aborted socket cleanup require careful handling; higher baseline RAM. | **Fair.** Higher CPU per MB/s in async Python streaming; subtler disconnect/backpressure behavior under heavy seeking. |
| **Dual-Port Server** | **Trivial.** Two `http.Server` instances sharing one core service layer + clean graceful shutdown. | **Easy.** Two HTTP servers in one process. | **Moderate.** Requires two ASGI server instances in one loop or two processes. |
| **Admin Dashboard Packaging** | **Excellent.** `go:embed` bundles HTML/CSS/JS/PNG into a single static binary. | **Good.** Same language as JS frontends; ships full `node_modules`. | **Good.** Templates or static files bundled in image. |
| **Docker Image Footprint** | **Tiny** static binary on `alpine:3.21` (non-root UID/GID `10001`). | **Medium** Node runtime + deps. | **Medium** Python runtime + deps. |
| **SQLite & Persistence** | **Excellent.** Pure-Go `modernc.org/sqlite` (zero CGO needed). | **Good.** `better-sqlite3` (native addon) or `node:sqlite`. | **Excellent.** Built-in `sqlite3` / `aiosqlite`. |
| **Future: Jellyfin HLS / FFmpeg** | **Excellent.** Streaming playlist rewriting + `exec.CommandContext` process cleanup. | **Good.** Works well with stream transforms. | **Good.** Works, slightly higher overhead per segment. |

### Finalized Stack
- **Runtime:** Go **`1.26.0`** (stdlib `net/http`, `html/template`, `embed`, `log/slog`, `crypto/aes`, `crypto/sha256`).
- **Dependencies (minimal, zero CGO):**
  - `modernc.org/sqlite v1.64.0` (pure-Go SQLite, WAL mode)
  - `golang.org/x/crypto v0.62.0` (`argon2id` admin password hashing)
- **Admin Dashboard UI:** Server-rendered Go `html/template` + minimal vanilla `static/app.js` and `static/style.css` embedded via `go:embed` (no Node build stage, no HTMX dependency, zero inline scripts/styles).
- **Versioning:** Single `VERSION` file (`0.1.0`) embedded via `//go:embed VERSION`, overridable via `-ldflags "-X main.version=..."`.

---

## 3. System Architecture & Traffic Flows

### 3.1 Dual-Port Architecture

```text
                                 ┌───────────────────────────────────────────────────────────┐
                                 │                    FINRELAY CONTAINER                     │
                                 │                                                           │
  AIOStreams / Stremio ──────────┼──► Delivery Server (:7000)                                │
  (Docker bridge / reverse proxy)│      ├── GET       /health                                │
                                 │      ├── GET|HEAD  /logo.png                              │
                                 │      ├── GET       /{token}/manifest.json                 │
                                 │      ├── GET       /{token}/catalog/{type}/{id}[/{extra}] │
                                 │      ├── GET       /{token}/meta/{type}/{id}.json         │
                                 │      ├── GET       /{token}/stream/{type}/{id}.json       │
                                 │      ├── GET       /{token}/subtitles/{type}/{id}.json    │
                                 │      ├── POST      /{token}/watch_state/push/{type}/{id}  │
                                 │      └── GET|HEAD  /{proxiedToken}/proxy/{stream|sub|img} │
                                 │                         │                                 │
                                 │                         ▼                                 │
                                 │               Core Domain Services                        │
                                 │   (Jellyfin Client, Resolver + ProviderIds Index Cache,   │
                                 │    Playback Tracker + watch_state Dedupe, Zero-SSRF Proxy,│
                                 │    AES-256-GCM Crypto, SQLite WAL Store)                  │
                                 │                         ▲                                 │
                                 │                         │                                 │
  Admin Browser ─────────────────┼──► Admin Dashboard Server (:7001)                         │
  (127.0.0.1 / LAN / VPN only)   │      ├── Embedded Web UI (/setup, /login, /, /servers,    │
                                 │      │   /users, /users/{id}/edit, /settings, /static/*)  │
                                 │      └── Admin REST API (/api/*, CSRF + session cookie)   │
                                 └─────────────────────────┬─────────────────────────────────┘
                                                           │ (Per-User Jellyfin Token + DeviceId)
                                                           ▼
                                                   ┌───────────────┐
                                                   │   Jellyfin    │
                                                   │ (HTTP / HTTPS)│
                                                   └───────────────┘
```

### 3.2 Dual Manifest Delivery Modes (Every User Has Both)

Every FinRelay user automatically receives **two independent, cryptographically isolated manifest URLs** sharing a single Jellyfin account, `AccessToken`, `DeviceId`, and catalog/feature configuration:

#### 1. **Manifest Proxied** (`/{manifest_token}/manifest.json`)
```text
AIOStreams / Client ──(manifest, catalog, meta, stream, subs, images, video)──► FinRelay (:7000) ──► Jellyfin
                                                                                     │
                                                           (Playing / Progress / Stopped) ─────────► Jellyfin
```
- Strictly bound to **Proxied Mode** (ignores `?mode=direct` and any legacy `delivery_mode` DB value).
- Returns FinRelay `/proxy/...` URLs; Jellyfin's address and the user's `AccessToken` are **never** exposed.
- Tracks active playback via byte-stream consumption **and** accepts AIOStreams `watch_state` v2 push events.
- Manifest identity: `id = "org.finrelay.user.<short>"`, `name = "FinRelay · <ServerName>"`.

#### 2. **Manifest Direct** (`/{direct_manifest_token}/manifest.json`)
```text
AIOStreams / Client ──(manifest, catalog, meta, stream list, sub list, watch_state)──► FinRelay (:7000) ──► Jellyfin
AIOStreams / Client ──(video stream, subtitles, artwork)──────────────────────────────────────────────────► Jellyfin
```
- Strictly bound to **Direct Mode** and **blocked (`404`) from all `/proxy/*` routes**.
- Returns direct Jellyfin URLs built from the server's **Server URL**, carrying the user's `AccessToken`, `DeviceId`, and `PlaySessionId` so zero media bandwidth passes through FinRelay.
- Manifest identity: `id = "org.finrelay.user.<short>.direct"`, `name = "FinRelay · <ServerName> (Direct)"` so AIOStreams/Stremio can install both side by side without collision.
- Designed for **AIOStreams Variants** (for example: use **Manifest Proxied** with AIOStreams Built-in Proxy ON for remote clients, and switch via `header('x-forwarded-for')` to **Manifest Direct** with AIOStreams Built-in Proxy OFF for local LAN split-DNS playback).

### 3.3 URL Resolution Rules
| Setting | Scope | Purpose | Precedence / Default |
| :--- | :--- | :--- | :--- |
| `jellyfin_servers.url` | Jellyfin Server | Single server URL (HTTP or HTTPS) used by FinRelay for API/proxy calls and by **Manifest Direct** links returned to clients | Required (`http://...` or `https://...`, normalized without trailing slash, query, fragment, or userinfo) |
| `default_delivery_base_url` (**Delivery URL**) | Global Setting (optional) | Base URL for Manifest URLs in the Dashboard and `/proxy/...` links returned on **Manifest Proxied** | Global `Delivery URL` > sanitized `X-Forwarded-Proto` + `X-Forwarded-Host` > request `Host` / TLS (Dashboard falls back to `http://<os.Hostname()>:<deliveryPort>`, matching `hostname: finrelay` in Compose; `127.0.0.1` fallback if hostname invalid) |

---

## 4. Data Model & Security Design

### 4.1 SQLite Schema (`/data/finrelay.db`, WAL mode, `foreign_keys=ON`, `SetMaxOpenConns(1)`)

Embedded migrations under `src/store/migrations/` run automatically in transactions on startup and are recorded in `schema_migrations`:
- `001_init.sql` — initial tables & default `app_settings` rows
- `002_enable_images.sql` — adds `users.enable_images` (default `1`)
- `003_single_server_url.sql` — renames `jellyfin_servers.internal_url` → `url` and drops `public_url`
- `004_dual_manifest_tokens.sql` — adds nullable uniquely-indexed `users.direct_manifest_token_enc` and `users.direct_manifest_token_hash` (backfilled on startup by `ensureDirectManifestTokens`)

#### Tables
1. **`admin_accounts`**
   - `id` (PK), `username` (UNIQUE), `password_hash` (`argon2id` PHC format), `created_at`, `updated_at`
2. **`admin_sessions`**
   - `token_hash` (PK, SHA-256 of session cookie), `admin_id` (FK → `admin_accounts.id` `ON DELETE CASCADE`), `expires_at`, `created_at`
   - Indexes: `idx_admin_sessions_admin_id`, `idx_admin_sessions_expires_at`
3. **`jellyfin_servers`**
   - `id` (PK), `name`, `url` (HTTP or HTTPS), `is_default` (`0|1`), `created_at`, `updated_at`
   - Partial unique index: `idx_jellyfin_servers_single_default` (`WHERE is_default = 1`)
4. **`users`** (FinRelay User ↔ Jellyfin Account ↔ Dual Manifest Tokens)
   - `id` (PK, UUID)
   - `server_id` (FK → `jellyfin_servers.id` `ON DELETE RESTRICT`)
   - `display_name`
   - `jellyfin_username`, `jellyfin_user_id`
   - `jellyfin_access_token_enc` (AES-256-GCM encrypted `v1:...`)
   - `jellyfin_device_id` (UNIQUE, `finrelay-<user-uuid>`)
   - `auth_status` (`active` | `expired` | `error`)
   - `manifest_token_enc`, `manifest_token_hash` (UNIQUE — strictly bound to **Proxied Mode**)
   - `direct_manifest_token_enc`, `direct_manifest_token_hash` (UNIQUE partial index `WHERE IS NOT NULL` — strictly bound to **Direct Mode**, auto-generated & backfilled)
   - `show_catalog` (`0|1`), `enable_search` (`0|1`), `enable_subtitles` (`0|1`), `enable_images` (`0|1`, default `1`)
   - `stream_name_prefix` (optional; defaults to `"FinRelay"`)
   - `enabled` (`0|1` — disabling fails closed on **both** tokens immediately)
   - `last_seen_at`, `created_at`, `updated_at`
   - *Legacy retained columns (unused by UI/routing, kept for non-destructive upgrades):* `delivery_mode`, `delivery_base_url_override`, `direct_jellyfin_url_override`, `allowed_library_ids`
5. **`app_settings`** (key-value store)
   - `default_delivery_base_url` (**Delivery URL**, default `""`)
   - `playback_heartbeat_seconds` (default `10`, range `1–300`)
   - `playback_stop_grace_seconds` (default `30`, range `0–600`)
   - `log_level` (`debug` | `info` | `warn` | `error`, default `info`)
   - *Legacy retained key (defaulted to `proxied`, hidden from UI):* `default_delivery_mode`

### 4.2 Credential & Token Security
- **Master Key (`FINRELAY_SECRET_KEY`):** 32-byte key (64 hex chars or base64). If omitted, generated cryptographically on first boot and written atomically to `${FINRELAY_DATA_DIR}/master.key` (`0600` permissions on non-Windows).
- **Field Encryption:** AES-256-GCM with `v1:` prefix for Jellyfin `AccessToken`, `manifest_token`, and `direct_manifest_token`. All three are excluded from JSON (`json:"-"`) and `User.LogValue()`.
- **Jellyfin Login Flow (Zero Password Storage):**
  1. Admin enters Jellyfin username + password in **Add User** or **Re-authenticate**.
  2. FinRelay calls `POST {url}/Users/AuthenticateByName` with `Authorization: MediaBrowser Client="FinRelay", Device="FinRelay", DeviceId="<jellyfin_device_id>", Version="<version>"`.
  3. Password is cleared from memory immediately; only encrypted `AccessToken` + `User.Id` are persisted.
  4. On any upstream `401 Unauthorized`, FinRelay invalidates that user's resolver cache, sets `auth_status = 'expired'`, fails closed with `401`, and shows the **Re-auth Required** badge in the Dashboard.
- **Manifest Token Rotation:** Both tokens are 32-byte URL-safe random values (`base64url`), matched via SHA-256 lookup + constant-time comparison. Rotating **Manifest Proxied** or **Manifest Direct** immediately invalidates only that old URL (`404`) without affecting the other.
- **Log Redaction:** `redactDeliveryPath` masks the first path segment on non-`/health`, non-`/logo.png` routes with ASCII `...`; `redactAdminPath` prevents pasted tokens from appearing in 404 admin logs.

---

## 5. Delivery Server & Stremio Protocol (Port `7000`)

All routes use `withCORS` (`Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: GET, HEAD, POST, OPTIONS`, `Access-Control-Allow-Headers: Content-Type, Range, If-Range, If-None-Match, If-Modified-Since`) and `requestLogger` (`X-Request-Id`, `DEBUG` logs). Token-scoped routes pass through `withUser`, which calls `ResolveManifestToken`, rejects unknown/disabled tokens (`404`), rejects expired Jellyfin auth (`401`), blocks `/proxy/*` on `direct_manifest_token` (`404`), creates a per-request copy of `User` with the token-bound `DeliveryMode`, and throttles `last_seen_at` writes to at most once per minute. JSON responses use `SetEscapeHTML(false)` so `&` is not escaped to `\u0026`.

### 5.1 Stremio & Watch State Endpoints
1. **`GET /{token}/manifest.json`**
   - `id`: `org.finrelay.user.<short>` (Proxied) or `org.finrelay.user.<short>.direct` (Direct alias)
   - `name`: `FinRelay · <ServerName>` (falling back to `FinRelay`), with ` (Direct)` appended on the Direct alias
   - `version`: embedded `VERSION` (or `-ldflags` override)
   - `logo`: `{deliveryBase}/logo.png` when served over `https://`; falls back to `https://raw.githubusercontent.com/pradumnk-mahanta/finrelay/main/src/web/static/logo.png` on plain HTTP setups
   - `types`: `["movie", "series"]`
   - `idPrefixes`: `["jf:", "tt", "tmdb:", "tvdb:"]`
   - `resources`: `["catalog", "meta", "stream"]` (+ `"subtitles"` if `enable_subtitles`, plus `watch_state` object resource for `movie`/`series`)
   - `watchState`: `{ "version": 2, "push": { "events": ["start", "pause", "stop", "played", "unplayed"] } }`
   - `catalogs`: one catalog per accessible Jellyfin `movies`/`tvshows` library view (`id: "finrelay-lib-<viewId>"`, `name: "<viewName>"`, falling back to `finrelay-movies` / `finrelay-series` if views cannot be loaded). Marks `search` `isRequired: true` when `show_catalog` is false and `enable_search` is true.

2. **`GET /{token}/catalog/{type}/{id}.json` & `GET /{token}/catalog/{type}/{id}/{extra}.json`**
   - Reads raw final path segment from `r.URL.EscapedPath()` before `url.ParseQuery` so encoded `&` / `+` in search terms survive intact.
   - Queries `GetItems` scoped strictly to the user's Jellyfin permissions (`StartIndex=skip`, `Limit=100`, optional `ParentIDs` for library catalogs).
   - Emits `preferredStremioID`: validated `imdb` (`tt...`) → `tmdb:<id>` → `tvdb:<id>` → fallback `jf:<itemId>`.
   - Orders non-search catalogs according to Global Settings **Catalog Sort** (`DateCreated DESC` default, `SortName ASC`, or `PremiereDate DESC`); keeps search queries sorted alphabetically.
   - Omits `poster`, `logo`, and `background` when `enable_images` is false.

3. **`GET /{token}/meta/{type}/{id}.json`**
   - Resolves `jf:`, `tt`, `tmdb:`, or `tvdb:` via `src/resolver`.
   - Populates runtime, release info, rating, genres, cast (up to 12), directors, writers, and artwork (when `enable_images` is true).
   - For `series`, populates `videos` with `<metaID>:<season>:<episode>` (or `jf:<episodeId>` if `metaID` is `jf:`) and episode thumbnails (when `enable_images` is true).

4. **`GET /{token}/stream/{type}/{id}.json`** *(never calls `POST /Sessions/Playing`)*
   - **ID Resolution:** `jf:` resolves directly; external IDs (`tt`, `tmdb:`, `tvdb:`) try `AnyProviderIdEquals` first as a fast path and fall back to a per-user paginated `Fields=ProviderIds` index cached in memory (`5m` TTL, `30s` miss-refresh grace, invalidated on user updates/re-auth/401). Episodes strictly match `ParentIndexNumber == season && IndexNumber == episode` (season `0` allowed).
   - **Media Sources:** Iterates over **all** `MediaSources` from `POST /Items/{itemId}/PlaybackInfo` (`AutoOpenLiveStream: false`).
   - **AIOStreams-Targeted Formatting:**
     - `name`: `<prefix>\n<Resolution> <HDR>` (falls back to `<Container>` or `<prefix>`)
     - `description`: filename, tech summary (`Resolution • Codec • BitDepth • HDR • Audio • Container`), **audio line with regional-indicator flag emojis** (omitting ambiguous flags such as `tam`, `tel`, `cat`), plain-text `Subs:` line (no flags so AIOStreams never mistakes subtitle-only languages for audio), size (`📦`), bitrate, duration, and mode label (`Proxied`/`Direct`)
     - `behaviorHints`: `filename`, `folderName` (`<stem>.<missingProbedTags>` using `DDP` for EAC3 and atomic `DTS-HD.MA`/`DTS-X` so AIOStreams' `FileParser` extracts tags cleanly without overwriting filename identity), `videoSize`, `duration` (seconds), `bingeGroup`, `notWebReady`
     - `url`: `/proxy/stream/{itemId}/{mediaSourceId}` (**Manifest Proxied**) or `{srv.URL}/Videos/{itemId}/stream?static=true&mediaSourceId=...&api_key=...&DeviceId=...&PlaySessionId=...` (**Manifest Direct**)

5. **`GET /{token}/subtitles/{type}/{id}.json`**
   - Prefers `GetItem` (`Fields=...,MediaSources`) to avoid allocating unused `PlaySessionId`s, falling back to `GetPlaybackInfo` only when `MediaSources` is empty.
   - Emits text subtitle codecs (`srt`/`subrip`/`vtt`/`webvtt`/`ass`/`ssa`/`mov_text`); drops `.sub` (bitmap VobSub risk) and explicit bitmap codecs like `pgssub`/`dvdsub`/`dvbsub`.
   - Normalizes language to ISO-639-2 with `-forced` / `-sdh` ID suffixes.

6. **`POST /{token}/watch_state/push/{type}/{id}.json`** *(AIOStreams Watch State v2 push)*
   - `256 KiB` body limit; handles `start`, `pause`, `stop`, `played`, `unplayed`.
   - Ignores bulk `season`/`series` scopes, unknown events, duplicates (24h per-user event-ID dedupe), and non-Jellyfin IDs with `204 No Content` so AIOStreams never retries unrelated (e.g., debrid) playback.
   - Resolves candidates preferring native `jf:` IDs, then shared `ids` map (`imdb` → `tmdb` → `tvdb`, handling AIOStreams' two-id-space case like Kitsu `videoId` with IMDb `metaId`), then `videoId`/path/`metaId`.
   - Releases event-ID dedupe on transient errors (`502`) or expired Jellyfin auth (`401`).

### 5.2 Proxy, Health & Static Delivery Endpoints (Zero SSRF)
1. **`GET|HEAD /{token}/proxy/stream/{itemId}/{mediaSourceId}`** — validates IDs (`[a-zA-Z0-9_-]`, ≤ 128 chars), forwards `Range`/`If-Range`/`If-Modified-Since`/`If-None-Match`, streams via 64 KiB `io.CopyBuffer` with request context cancellation, reports bytes to `playback.Tracker` (GET `200`/`206` only), blocked on Direct tokens (`404`).
2. **`GET|HEAD /{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{streamIndex}.{ext}`** — allowlists `srt`/`vtt` and `streamIndex` `0–9999`, strips `Content-Disposition`, streams via 64 KiB buffer, blocked on Direct tokens (`404`).
3. **`GET|HEAD /{token}/proxy/image/{itemId}/{imageType}`** — returns `404` when `!user.EnableImages` or via Direct token; allowlists `Primary`/`Backdrop`/`Logo`/`Thumb`/`Banner` and safe query params (`maxWidth`, `maxHeight`, `quality`, `tag`); **strips `Content-Disposition`**; defaults `Cache-Control: public, max-age=86400`.
4. **`GET /health`** — returns `{ "status": "ok"|"degraded", "version": "...", "db": "ok"|"error" }` (`503` if DB ping fails).
5. **`GET|HEAD /logo.png`** — serves the embedded 256×256 PNG brand icon (`Content-Type: image/png`, `Cache-Control: public, max-age=86400`).

---

## 6. Playback Tracking & Scrobbling

FinRelay supports two coordinated reporting paths inside `src/playback/tracker.go`:

1. **Proxied Byte-Stream Tracking (works with any Stremio/Nuvio/web client on Manifest Proxied):**
   - Keyed per user; ignores `HEAD` and tiny probes until transferring **256 KiB** or staying open for **2s**.
   - Coalesces concurrent/sequential HTTP `Range` requests for the same `(user, itemId, mediaSourceId)` into one Jellyfin session.
   - Reports `POST /Sessions/Playing`, periodic `POST /Sessions/Playing/Progress` heartbeats (configurable, default `10s`), and `POST /Sessions/Playing/Stopped` after the configurable grace window (default `30s`) or on item switch / graceful shutdown (15s drain in `main.go`, `stop_grace_period: 20s` in Compose).
2. **AIOStreams Watch State v2 Push (works for both Direct and Proxied Jellyfin-client playback in AIOStreams):**
   - Processes `start`, `pause`, `stop`, `played`, and `unplayed` events with exact `positionMs` / `durationMs` timestamps.
   - Upgrades an already-active Proxied session in place instead of emitting duplicate `Playing` calls.
   - Enforces a 4-hour idle safety timeout and surfaces `is_paused` and `source` (`proxy` vs. `watch_state`) in `/api/sessions` and the Overview page.
   - *Note:* Plain Stremio-protocol clients (e.g., Stremio / Nuvio using `manifest.json`) only send raw HTTP `Range` requests and do not emit `watch_state` events, so they require **Manifest Proxied** for Jellyfin "Now Playing" tracking.

---

## 7. Admin Dashboard & REST API (Port `7001`)

Isolated entirely on `FINRELAY_ADMIN_PORT` (`7001`), protected by `argon2id` password hashing, `HttpOnly`/`SameSite=Lax` (conditional `Secure`) session cookies, CSRF tokens (`X-CSRF-Token` / `csrf_token` + `Origin` check), `10/min` per-IP auth rate limiting (`ratelimit.go`), and strict CSP (`default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'`).

### Web UI Pages (`src/web/templates/`)
1. **Setup / Login (`auth.html`)** — one-time admin creation (skipped when `FINRELAY_ADMIN_USER` / `FINRELAY_ADMIN_PASSWORD` bootstrap an account) and login.
2. **Overview (`overview.html`)** — DB health, version, Delivery port, server/user counts, and live auto-polling (`/api/sessions` every 5s) active playback sessions table (User, Title, Mode, Progress, Elapsed, Status: `Streaming`, `Playing`, `Paused`, `Grace Window`).
3. **Jellyfin Servers (`servers.html`)** — add/edit/delete servers with **Server Name**, **Server URL** (HTTP or HTTPS), default flag, and live **Test Connection** (`/System/Info/Public`).
4. **Users & Manifests (`users.html`, `user_edit.html`)**:
   - **Add User:** server selector (`Name (URL)`), Display Name, Jellyfin Username/Password (discarded immediately), optional Stream Name Prefix, and feature toggles (`Show Discover/Home Catalogs`, `Enable Search`, `Enable Subtitles`, `Enable Images`) with SSL/HTTPS note.
   - **User Cards (`users.html`):** always display **Manifest Proxied** and **Manifest Direct** (each with Copy button), status badges (`Re-auth Required`, `Auth Error`, `Disabled`), and uniform action buttons (`Configure & Test`, `Rotate Token`, `Delete`).
   - **Configure & Test (`user_edit.html`):** **Manifests** card (`Manifest Proxied` and `Manifest Direct`, each with Copy + Rotate), **Catalog & Feature Settings** card (top-right `Enabled` pill toggle, Display Name, Stream Name Prefix, catalog/search/subtitles/images checkboxes + SSL note, bottom-right `Save Settings`), **Built-In Stream & Subtitle Lookup Tester** (always previews Proxied output with host port rewritten to Delivery port), and **Re-authenticate Jellyfin** card.
5. **Global Settings (`settings.html`)** — **Delivery URL**, **Log Level** (live update, defaults to `info`), **Playback Heartbeat Interval**, and **Playback Stop Grace Period**.
6. **Error Page (`error.html`)** — styled `404`/`500` views.

### Admin REST API (`src/server/admin.go`, `admin_api.go`)
- Public: `GET /api/status` (hides counts when unauthenticated), `POST /api/auth/login`, `POST /api/auth/logout`
- Sessions: `GET /api/sessions`
- Servers: `GET|POST /api/servers`, `POST /api/servers/test`, `PUT|DELETE /api/servers/{id}`, `POST /api/servers/{id}/test`
- Users: `GET|POST /api/users`, `GET|PUT|DELETE /api/users/{id}`, `POST /api/users/{id}/rotate-token`, `POST|DELETE /api/users/{id}/direct-token`, `POST /api/users/{id}/reauth`, `POST /api/users/{id}/lookup`
- Settings: `GET|PUT /api/settings`

---

## 8. Future Transcoding Readiness

Although v1 focuses on Direct Play / Direct Stream, the codebase keeps clean seams for adding transcoding without refactoring core routing:
1. **Strategy Boundary:** `DirectPlayStrategy` (current `/Videos/{id}/stream?static=true`) can sit beside a future `JellyfinHLSStrategy` (`/Videos/{id}/master.m3u8` + proxied HLS playlist rewriting + `DELETE /Videos/ActiveEncodings` on session stop) or `LocalFFmpegStrategy`.
2. **Per-User Profile Extension:** Adding `allow_transcode`, `max_bitrate_bps`, or `prefer_codec` columns requires only a new additive migration in `src/store/migrations/` without breaking existing manifests.

---

## 9. Actual Repository Layout

```text
finrelay/
├── main.go                                 # Entrypoint: embedded VERSION, config, store, dual HTTP servers, graceful shutdown
├── VERSION                                 # Single source of truth for app version (auto-bumped on main merges by CI)
├── go.mod / go.sum                         # Go 1.26.0, modernc.org/sqlite, golang.org/x/crypto
├── Dockerfile                              # Multi-stage cross-arch static Go build (alpine:3.21, non-root UID 10001)
├── docker-compose.yml                      # Example deployment (hostname: finrelay, PUID:PGID, stop_grace_period: 20s)
├── .dockerignore / .gitignore / .env.example
├── .vscode/launch.json                     # Local VS Code Go debug config (loads .env, sets debug log + ./data)
├── .github/workflows/docker-publish.yml    # Vet/test, auto-bump VERSION, multi-arch GHCR publish (actions/checkout@v6)
├── src/
│   ├── config/
│   │   ├── config.go                       # FINRELAY_* env parsing, validation, slog redaction
│   │   └── config_test.go
│   ├── crypto/
│   │   ├── crypto.go                       # Master key load/create (0600), v1: AES-256-GCM, SHA-256, argon2id, RedactToken
│   │   └── crypto_test.go
│   ├── store/
│   │   ├── store.go                        # SQLite WAL open, pragmas, migrations, direct token backfill
│   │   ├── migrate.go                      # Embedded SQL migration runner (schema_migrations)
│   │   ├── migrations/
│   │   │   ├── 001_init.sql
│   │   │   ├── 002_enable_images.sql
│   │   │   ├── 003_single_server_url.sql
│   │   │   └── 004_dual_manifest_tokens.sql
│   │   ├── models.go                       # Structs, DeliveryMode/AuthStatus enums, URL normalization, LogValue redaction
│   │   ├── admin.go                        # Admin accounts & cookie sessions
│   │   ├── servers.go                      # Jellyfin server CRUD (single URL + partial unique default index)
│   │   ├── users.go                        # User CRUD, ResolveManifestToken, dual token rotation/backfill
│   │   ├── settings.go                     # App settings get/update
│   │   └── store_test.go                   # Migration idempotency, v2->v3 upgrade, dual token & backfill tests
│   ├── jellyfin/
│   │   ├── models.go                       # Jellyfin API payloads (including BitDepth)
│   │   ├── lang.go                         # ISO-639-2 mapping, display names, unambiguous audio flag emojis
│   │   ├── media.go                        # MediaInfo parsing (resolution, HDR/DV, codecs, channels, duration, size)
│   │   ├── client.go                       # Per-user Jellyfin client, ProviderIds index, playback & played/unplayed APIs
│   │   └── jellyfin_test.go                # Mock Jellyfin tests including AnyProviderIdEquals fallback
│   ├── resolver/
│   │   ├── resolver.go                     # ParseID (jf:, tt, tmdb:, tvdb:) + TTL cache + ProviderIds index cache
│   │   └── resolver_test.go
│   ├── stremio/
│   │   ├── types.go                        # Manifest (+Logo, WatchState), Catalog, Meta, Stream, Subtitles types
│   │   ├── urls.go                         # Delivery URL & Direct URL resolution and link builders
│   │   ├── urls_test.go
│   │   └── handlers.go                     # Manifest, Catalog, Meta, Stream, Subtitles, WatchStatePush handlers
│   ├── proxy/
│   │   ├── proxy.go                        # Zero-SSRF 64 KiB streaming proxies (video Range/HEAD, srt/vtt, images)
│   │   └── proxy_test.go
│   ├── playback/
│   │   ├── tracker.go                      # Range coalescing, heartbeat/grace lifecycle, watch_state v2 dedupe & upgrades
│   │   └── tracker_test.go
│   ├── server/
│   │   ├── delivery.go                     # Delivery mux (:7000), token/mode binding, /logo.png, CORS, token redaction
│   │   ├── admin.go                        # Admin mux (:7001), security headers/CSP, session/CSRF, defaultDeliveryHost()
│   │   ├── admin_api.go                    # /api/* JSON endpoints + Lookup Tester
│   │   ├── admin_ui.go                     # Server-rendered page & form handlers
│   │   ├── ratelimit.go                    # Per-IP auth rate limiter (10/min)
│   │   ├── server_test.go                  # Dual-port isolation tests
│   │   ├── delivery_test.go                # Multi-user isolation, dual tokens, EnableImages, /logo.png, formatting
│   │   ├── admin_test.go                   # Auth, CSRF, rate limit, API/HTML checks, default host, dual tokens
│   │   └── watch_state_test.go             # watch_state v2 Direct/Proxied lifecycle, dedupe, two-id-space tests
│   └── web/
│       ├── embed.go                        # go:embed templates & static assets + LogoPNG()
│       ├── static/
│       │   ├── app.js                      # Vanilla JS: copy, connection test, lookup tester, /api/sessions polling
│       │   ├── logo.png                    # 256x256 PNG brand icon
│       │   └── style.css                   # Dark UI theme, pill toggles, uniform buttons
│       └── templates/
│           ├── layout.html                 # Shell, favicon, topbar brand icon, nav
│           ├── auth.html                   # Setup / Login
│           ├── overview.html               # Stats + live active sessions table
│           ├── servers.html                # Single Server Name & Server URL CRUD + test
│           ├── users.html                  # Add User + user cards (Manifest Proxied & Manifest Direct)
│           ├── user_edit.html              # Dual manifests, catalog/feature settings, lookup tester, re-auth
│           ├── settings.html               # Delivery URL, Log Level, heartbeat, stop grace
│           └── error.html                  # Styled error page
├── AGENTS.md
├── PROJECT.md
├── IMPLEMENTATION_PLAN.md
└── README.md
```

---

## 10. Phased Implementation Status

### [x] Phase 0 — Foundation & Bootstrap (Complete)
- Go module (`go.mod`), `src/` layout, structured JSON `log/slog` logging.
- `src/config` (env parsing, distinct port check, `LogValue` redaction) + tests.
- `src/crypto` (atomic `master.key`, `v1:` AES-256-GCM, SHA-256 token hashing, `argon2id`, `RedactToken`) + tests.
- `src/store` (SQLite WAL, foreign keys, embedded migrations `001`–`004`) + tests.
- `Dockerfile`, `docker-compose.yml`, `.env.example`, `.vscode/launch.json`.

### [x] Phase 1 — Jellyfin Per-User Client & ID Resolver (Complete)
- `src/jellyfin` (`GetPublicSystemInfo`, `AuthenticateByName`, `GetUserViews`, `GetItems`, `GetItem`, `GetEpisodes`, `GetProviderIDIndex`, `FindItemByProviderID` with `AnyProviderIdEquals` fallback, `GetPlaybackInfo`, `ReportPlaybackStart|Progress|Stopped`, `MarkItemPlayed|Unplayed`, `lang.go`, `media.go`).
- `src/resolver` (`jf:`, `tt`, `tmdb:`, `tvdb:` with season/episode including season `0`, TTL cache + cached per-user `ProviderIds` index, `InvalidateUser`).
- Unit tests against mock `httptest` Jellyfin servers.

### [x] Phase 2 — Stremio Delivery Server on `:7000` (Complete)
- Direct `net/http` Stremio endpoints (`manifest`, `catalog` per library view, `meta`, `stream`, `subtitles`, `watch_state/push`), `/health`, `/logo.png`, CORS, and `withUser` token/mode isolation.
- Dual manifest tokens (**Manifest Proxied** + **Manifest Direct**) with independent rotation and `.direct` / ` (Direct)` manifest differentiation.
- Multi-user isolation, `EnableImages` gating, `preferredStremioID`, AIOStreams `StreamParser` formatting, and encoded search-query handling tested in `src/server/delivery_test.go`.

### [x] Phase 3 — Zero-SSRF Proxy & Playback Tracking (Complete)
- `src/proxy` (`Range`/`206`/`HEAD`, 64 KiB `io.CopyBuffer`, context cancellation, `srt`/`vtt` allowlist, image type/query allowlist, `Content-Disposition` stripping).
- `src/playback` (Range coalescing, 256 KiB / 2s activation, heartbeats, grace-windowed stop, item-switch stop, shutdown flush, `watch_state` v2 push dedupe & in-place session upgrade, 4h idle timeout).
- Tested in `src/proxy/proxy_test.go`, `src/playback/tracker_test.go`, and `src/server/watch_state_test.go`.

### [x] Phase 4 — Admin Dashboard on `:7001` (Complete)
- Embedded Go `html/template` + vanilla JS/CSS UI (`auth`, `overview`, `servers`, `users`, `user_edit`, `settings`, `error`), session cookies, CSRF + `Origin` checks, `10/min` login rate limiting, strict CSP, and secret/path redaction.
- Single Server Name/URL management, dual copyable/rotatable manifests, built-in Lookup Tester, live sessions polling, and live Log Level updates.
- Tested in `src/server/server_test.go` (port isolation) and `src/server/admin_test.go`.

### [x] Phase 5 — AIOStreams Integration, Hardening & Release Pipeline (Complete)
- Validated live against Jellyfin `12.4.0` + AIOStreams (HTTPS/SSL relay findings, `JELLYFIN_IMAGE_DELIVERY=relay`, `ALLOW_PRIVATE_URLS`, AIOStreams Variants with `enable`/`disable presets[...]`).
- Multi-arch (`linux/amd64`, `linux/arm64`) GitHub Actions workflow publishing to GHCR on pushes/merges to `main` with `VERSION` auto-increment and `actions/checkout@v6` for SHA-256 Git repos.
- Documentation (`README.md`, `PROJECT.md`, `IMPLEMENTATION_PLAN.md`, `AGENTS.md`) synchronized with the as-built codebase.

### [ ] Phase 6 — Future Enhancements (Post-v1 Backlog)
- **AIOStreams Marketplace Preset:** Contribute `finrelay.ts` (`FinRelayPreset` + `FinRelayStreamParser`) to `Viren070/AIOStreams`.
- **AIOStreams `watchState.pull` Support:** Sync Jellyfin Continue Watching / watched state back into AIOStreams.
- **Jellyfin-Delegated HLS Transcoding:** Opt-in per-user transcoding with HLS playlist rewriting in Proxied Mode and `ActiveEncodings` cleanup on stop.
- **Optional Local Remuxing / Transcoding:** Bounded FFmpeg worker integration.
- **Optional Redirect-Beacon Mode:** Lightweight `302` start-detection beacon for Direct Mode without proxying video bytes.
- **Nuvio ↔ Jellyfin Watch-State Sync (Planned):** Per-user polled sync of watched movies/episodes and resume positions (works with Manifest Direct); see [Section 12](#12-planned-enhancement-nuvio-jellyfin-watch-state-sync).
- **Standalone Local Subtitles:** Optional IMDb-matched local subtitle folder support.
- **Prometheus Metrics / Webhooks:** Optional observability endpoints.

---

## 11. Variations from Original Plan

The table below tracks every deliberate change made between the original blueprint and the finished implementation:

| # | Area | Original Plan | Implemented Variation | Why |
| :--- | :--- | :--- | :--- | :--- |
| 1 | **Delivery Mode Selection** | Single manifest token + per-user `delivery_mode` toggle & `default_delivery_mode` setting | Removed mode selectors from Settings & Users UI; **every user automatically gets both `Manifest Proxied` and `Manifest Direct` tokens** (migration `004` + startup backfill). Primary token is strictly `proxied`; secondary token is strictly `direct`, blocked from `/proxy/*`, and emits `.direct` / ` (Direct)` manifest ID/name. Legacy columns stay in SQLite unused. | Eliminates duplicating Jellyfin accounts/devices for AIOStreams Variants (e.g., remote Proxied vs. home LAN Direct) and prevents `?mode=direct` privilege/token downgrades. |
| 2 | **Jellyfin Server URLs** | Separate `internal_url` and optional `public_url` columns | Simplified to a **single `Server Name` + `Server URL`** (HTTP or HTTPS) via migration `003_single_server_url.sql`. | Matches real deployments (including split-horizon DNS) and removes confusing dual-URL forms. |
| 3 | **URL Overrides & Default Host** | Per-user `delivery_base_url_override` / `direct_jellyfin_url_override` + `127.0.0.1` fallback | Removed per-user URL overrides from UI & URL resolution; renamed setting to **`Delivery URL`**; Dashboard defaults to `http://<os.Hostname()>:<deliveryPort>` (with `hostname: finrelay` in `docker-compose.yml`, falling back to `127.0.0.1`). | Keeps configuration centralized and shows container-addressable defaults out of the box. |
| 4 | **Library Selection** | Per-user `allowed_library_ids` checkboxes + `/libraries` API | Removed library checkboxes and `/api/users/{id}/libraries`; library visibility is derived strictly from Jellyfin account permissions. Each accessible `movies`/`tvshows` view becomes its own Stremio catalog (`finrelay-lib-<viewId>`). | Prevents drifting duplicate permission configs and surfaces real Jellyfin library names as catalogs. |
| 5 | **Provider ID Lookup** | Query Jellyfin via `AnyProviderIdEquals` | Tries `AnyProviderIdEquals` first, then falls back to a cached per-user paginated `Fields=ProviderIds` index (`5m` TTL, `30s` miss-refresh grace). | Stock Jellyfin (verified on `12.4.0`) ignores `AnyProviderIdEquals` and returns unfiltered items. |
| 6 | **Image Toggle & SSL Handling** | Always emit image URLs | Added per-user `enable_images` (migration `002`, default `true`). When off, catalog/meta/episode image URLs are omitted and `/proxy/image/*` returns `404`. Added UI hints explaining HTTPS/SSL requirement (and documented AIOStreams `JELLYFIN_IMAGE_DELIVERY=relay`). | Prevents mixed-content/`NS_ERROR_GENERAL` errors when HTTPS web UIs cannot reach plain HTTP image hosts. |
| 7 | **Branding & Logo** | Plain server/prefix manifest name, no logo endpoint | Manifest name is `FinRelay · <ServerName>` (with ` (Direct)` suffix on Direct alias); Jellyfin `Client`/`Device` are both `"FinRelay"`; embedded 256×256 PNG served at `GET|HEAD /logo.png` & `/static/logo.png` (favicon + topbar). `manifest.logo` uses `{deliveryBase}/logo.png` over HTTPS and falls back to `raw.githubusercontent.com/.../logo.png` over HTTP. | Clean identity inside AIOStreams/Stremio and works in HTTPS web UIs even when FinRelay runs on plain HTTP inside Docker. |
| 8 | **AIOStreams Stream Metadata** | Basic filename/videoSize/description | Added `behaviorHints.duration` (seconds) and `behaviorHints.folderName` (`<stem>.<missingProbedTags>`, `DDP` for EAC3, atomic `DTS-HD.MA`/`DTS-X`), `BitDepth`, unambiguous flag emojis strictly on the audio line (omitting `tam`/`tel`/`cat`, never on `Subs:`), and `SetEscapeHTML(false)` JSON encoding. | Matches AIOStreams' `StreamParser` / `FileParser` rules so filters, formatters, and bitrate/duration calculations work cleanly without corrupting filename identity. |
| 9 | **Subtitle Codecs** | `srt`, `subrip`, `vtt`, `webvtt`, `ass`, `ssa`, `sub` | Keeps text formats `srt`, `subrip`, `vtt`, `webvtt`, `ass`, `ssa`, `mov_text` (Jellyfin converts embedded text tracks to `.srt` on demand); drops `.sub` (bitmap VobSub risk) and explicit bitmap codecs (`pgssub`, `dvdsub`, `dvbsub`, etc.). | Preserves real-world anime (`ass`/`ssa`) and MP4 (`mov_text`) subtitles while avoiding broken bitmap tracks. |
| 10 | **Watch State v2 Push** | Deferred / Direct Mode had no FinRelay tracking | Implemented AIOStreams `watch_state` v2 push (`POST /{token}/watch_state/push/{type}/{id}.json`) with 24h dedupe, two-id-space `ids` map resolution, in-place upgrade of Proxied sessions, and 4h idle timeout. | Enables live Overview & Jellyfin tracking for Jellyfin-client playback in AIOStreams even in Direct Mode. (`watchState.pull` remains backlog.) |
| 11 | **Dashboard Frontend** | Go `html/template` + HTMX | Go `html/template` + minimal vanilla `static/app.js` + `static/style.css` with strict CSP (no `unsafe-inline`), zero third-party JS dependencies, top-right pill toggle, uniform bottom-right action buttons, and 5s `/api/sessions` polling. | Simpler, zero external CDN/runtime dependency, strict CSP compliance. |
| 12 | **Repo Layout & Go Version** | `cmd/` + `internal/` on Go `1.23+` | `main.go` at repo root, packages under `src/`, co-located `*_test.go` files, Go `1.26.0`, `modernc.org/sqlite v1.64.0`, `golang.org/x/crypto v0.62.0`. | Matches user preference for flatter root/src layout and current dependency requirements. |
| 13 | **Admin Security & UX** | Basic auth + login cookie | Added `10/min` per-IP auth rate limiter, CSRF token + `Origin` verification, `redactAdminPath`, unauthenticated `/api/status` hiding counts, and Lookup Tester rewriting host port to Delivery port while forcing Proxied preview. | Hardens admin surface and avoids leaking Jellyfin tokens or pasted manifest tokens. |
| 14 | **CI/CD & Versioning** | Standard `actions/checkout@v4`, branch-based image `VERSION` | Created root `VERSION` (`0.1.0`) embedded via `//go:embed`, `Dockerfile` `ARG VERSION=""`, `actions/checkout@v6` (for SHA-256 Git repos), `push` to `main` only (removed `pull_request`, `tags: ['v*']`, and `workflow_dispatch`), and auto patch bump on pushes/merges to `main`. | Fixes `main` appearing as Jellyfin device version, resolves SHA-256 repo checkout failures in GitHub Actions, and avoids non-`main` runs. |
| 15 | **Docker Compose Runtime** | Fixed UID `10001`, default container hostname | Added `user: "${PUID:-10001}:${PGID:-10001}"` (plus optional `PUID`/`PGID` in `.env.example`) and `hostname: finrelay`. | Simplifies host bind-mount permissions and makes `os.Hostname()` default to `finrelay` inside Docker. |
| 16 | **Original Section 11 Decisions** | Open pre-Phase-0 questions | All resolved: Go selected, embedded templates + vanilla JS selected, multi-server schema retained, Direct Mode supplemented with `watch_state` v2 push (redirect-beacon still optional in Phase 6). | Implementation complete. |

---

## 12. Planned Enhancement: Nuvio-Jellyfin Watch-State Sync

> **Status:** **Planned (not yet implemented).** Captures the design for built-in per-user watch-history and resume-progress sync between **Nuvio** and **Jellyfin** without an extra bridge container, based on the unofficial Supabase RPC contract documented in `rierarizzo/nuvio-aio-bridge` (`docs/nuvio-api.md` / `ARCHITECTURE.md`).

### 12.1 Scope & Limitations
- **In scope (v1):** Per-user sync of watched movies/episodes and resume positions (`PlaybackPositionTicks` ↔ `position`/`duration` ms) between each user's Nuvio profile (`profile_index` `1–6`) and Jellyfin account, including when playing via **Manifest Direct**.
- **Explicit non-goals / limitations:**
  - **Not live "Now Playing":** Nuvio's backend stores persisted watch/progress rows rather than live playback events. Sync is near-real-time polled, and FinRelay must **never** synthesize `POST /Sessions/Playing` calls from polled rows (preserving the *No False Playback Logging* invariant).
  - **Unofficial API risk:** Nuvio's Supabase RPC endpoints (`sync_pull_*` / `sync_push_*`) are undocumented and may change without notice.
  - **IMDb IDs only in v1:** Items without a bare IMDb `tt...` ID are skipped rather than guessed. Non-`movie`/`series` rows (e.g., `sport`) and show-level series rows lacking `season`/`episode` are ignored.
  - **Library / Favorites sync deferred:** `sync_push_library` is a full snapshot replace (a partial read or bug could wipe a large Nuvio library), so it is excluded from v1.
  - **No plaintext Nuvio passwords:** Only encrypted `access_token` and `refresh_token` values are persisted.

### 12.2 Database Schema (`src/store/migrations/005_watch_sync.sql` + `src/store/sync.go`)
1. **`user_sync_configs`** (one row per FinRelay user; `user_id` PK, FK → `users.id` `ON DELETE CASCADE`):
   - `provider` (`'nuvio'`, CHECK constraint leaving room for future providers such as `'stremio'`)
   - `enabled` (`0|1`), `direction` (`'nuvio_to_jellyfin' | 'jellyfin_to_nuvio' | 'bidirectional'`, default `'nuvio_to_jellyfin'`)
   - `api_base_url` (validated via `store.NormalizeBaseURL`; default `https://api.nuvio.tv`)
   - `anon_key_enc` (optional `v1:` encrypted override for self-hosted Supabase backends)
   - `account_email`, `profile_index` (`1–6`), `profile_name`
   - `access_token_enc`, `refresh_token_enc` (AES-256-GCM `v1:` — persisting `refresh_token_enc` is required because Nuvio's refresh token is single-use and rotates on every refresh)
   - `token_expires_at`, `auth_status` (`'active' | 'expired' | 'error'`)
   - `poll_interval_seconds` (default `60`, bounded `30–3600`)
   - `last_sync_at`, `last_sync_status` (`'ok' | 'partial' | 'error'`), `last_sync_error` (sanitized), `last_pulled_count`, `last_pushed_count`, `created_at`, `updated_at`
2. **`user_sync_state`** (persistent cursor & echo-suppression ledger):
   - PK `(user_id, item_key)` where `item_key` is `movie:<imdb>` or `ep:<imdb>:<season>:<episode>`
   - `jellyfin_item_id`, `played`, `position_ms`, `duration_ms`, `last_source` (`'nuvio' | 'jellyfin' | 'baseline'`), `last_updated_ms`, `nuvio_progress_key` (required by `sync_delete_watch_progress`), `updated_at`
- All token/key fields are excluded via `json:"-"` and redacted in `LogValue()`.

### 12.3 Nuvio Client (`src/nuvio/`)
Stdlib `net/http` only (zero new dependencies), reusing `SameOriginRedirectPolicy` and bounded `io.LimitReader` decoding with typed `ErrUnauthorized`, `ErrRefreshTokenUsed`, and sanitized `APIError`:
- **Auth:**
  - `POST {base}/auth/v1/token?grant_type=password` (`SignIn`)
  - `POST {base}/auth/v1/token?grant_type=refresh_token` (`Refresh`)
- **RPC (`POST {base}/rest/v1/rpc/{function}`):**
  - `sync_pull_profiles` (`{}`)
  - `sync_pull_watched_items` (paginated to exhaustion via `p_page` / `p_page_size`)
  - `sync_pull_watch_progress` (`{p_profile_id, p_limit}` — explicitly **no** `p_offset`, which returns 404 on PostgREST)
  - `sync_push_watched_items`, `sync_delete_watched_items`
  - `sync_push_watch_progress`, `sync_delete_watch_progress` (`{p_progress_key: <progress_key>}`)
- Keep `sync_pull_library` / `sync_push_library` out of v1.

### 12.4 Jellyfin Watch-State Extensions (`src/jellyfin/`)
Strictly per-user `Creds` (no shared API key):
- Add `UserData` (`PlaybackPositionTicks`, `Played`, `LastPlayedDate`, `PlayedPercentage`) to `jellyfin.Item` (requested only in sync queries to keep catalog/meta responses lean).
- `GetUserWatchState(ctx, baseURL, creds)` — paginated Movies & Episodes scan with `Fields=ProviderIds,UserData,RunTimeTicks,ParentIndexNumber,IndexNumber,SeriesId` plus a Series `ProviderIds` map so episodes resolve to `<showImdb>:<season>:<episode>`.
- `UpdateItemUserData(ctx, baseURL, creds, itemID, req)` — `POST /Users/{userId}/Items/{itemId}/UserData` updating `Played`, `PlaybackPositionTicks`, and `LastPlayedDate` without calling `/Sessions/Playing`.

### 12.5 Sync Engine (`src/syncer/`)
- **`TokenManager` (per-user mutex):** Single-flight proactive refresh (e.g., 5 minutes before expiry), atomically persisting rotated `refresh_token_enc` + `access_token_enc` to SQLite before releasing the lock. On `401` or `refresh_token_already_used`, marks `auth_status = 'expired'` and pauses polling that user until re-authenticated.
- **Scheduler & Lifecycle:** Wired into `main.go`, running per-user non-overlapping syncs at `poll_interval_seconds` with jitter and exponential backoff on transient failures, canceled cleanly before `st.Close()`. Exposes `SyncUserNow(ctx, userID)` for manual triggers.
- **Reconciliation rules:**
  - **Filtering:** Skip non-`movie`/`series` rows (e.g., `sport`), show-level series rows without `season`/`episode`, and items missing a bare `tt...` IMDb ID.
  - **Thresholds:** Treat `positionMs / durationMs >= 0.90` (or `position == duration`) as watched (clearing resume progress rather than pushing 100%). Ignore tiny probes below `5%` or `< 30s`.
  - **First-run baseline:** When `user_sync_state` is empty, perform a non-destructive merge (union of watched items, newest timestamp wins for progress) and record the baseline so subsequent runs only push/pull deltas.
  - **Echo suppression:** Only propagate changes differing from `user_sync_state` to prevent ping-pong loops in `bidirectional` mode.
  - **Partial-read safety:** Any failed Nuvio or Jellyfin read aborts that phase without deleting or clearing existing state.
  - **Active playback guard:** Check `playback.Tracker` and defer overwriting `PlaybackPositionTicks` for items with an active proxied or `watch_state` session.
  - **Jellyfin `401` handling:** Invoke the existing `onUnauthorized` hook.
  - **Nuvio unknown-title progress quirk:** `sync_push_watch_progress` returns `204` but silently drops entries for titles not already in the Nuvio profile's library or watched history; count and report these as skipped in v1 rather than silently modifying the user's Nuvio library.

### 12.6 Admin Dashboard & REST API (Port `7001` only)
Strictly isolated on the Admin server (no new routes on Delivery port `:7000`):
- **REST API** (`src/server/admin_api.go`, behind session + CSRF + `Origin` check + auth rate limit on login/profile lookup):
  - `POST /api/users/{id}/sync/nuvio/profiles` — ephemeral password grant to list profiles (`1–6`); password discarded immediately
  - `GET /api/users/{id}/sync` — secret-free sync status snapshot
  - `PUT /api/users/{id}/sync` — connect/re-auth/update profile, direction, poll interval, enabled, and optional self-hosted URL/key
  - `POST /api/users/{id}/sync/run` — trigger manual sync and return pulled/pushed/skipped counts
  - `DELETE /api/users/{id}/sync` — disconnect and remove encrypted tokens + `user_sync_state`
- **UI card** (`src/web/templates/user_edit.html`, `src/server/admin_ui.go`, `src/web/static/app.js`):
  - Connect flow (Email, Password, Load Profiles dropdown, optional collapsible Advanced section for self-hosted Supabase URL + anon key).
  - Configured view (Enabled toggle, Direction, Poll Interval, Auth/Sync status badges, last sync timestamp/counts, `Sync Now`, `Re-authenticate`, `Disconnect`).
  - Inline note explaining that Nuvio sync is unofficial, polled (not live "Now Playing"), and works with Manifest Direct.

### 12.7 Test Plan (`httptest` mocks, zero external deps)
- **`src/store/store_test.go`:** Migration `005`, encrypted token round-trip, cascade delete on user removal.
- **`src/nuvio/client_test.go`:** Password grant, rotating refresh token, `refresh_token_already_used`, `sync_pull_watch_progress` asserting no `p_offset`, watched pagination to exhaustion, `sport`/show-level filtering, `progress_key` delete payload.
- **`src/jellyfin/jellyfin_test.go`:** `GetUserWatchState` pagination, `UserData` parsing, `UpdateItemUserData` payload.
- **`src/syncer/syncer_test.go`:** Multi-user isolation, single-flight refresh persistence across store reopen, first-run baseline safety, bidirectional echo suppression, partial-read failure safety, active `playback.Tracker` deferral, `90%`/`5%` thresholds, Jellyfin/Nuvio `401` expiry, non-IMDb skip handling.
- **`src/server/admin_test.go`:** CSRF + rate limiting, zero secret leakage in responses/logs, dual-port isolation (`:7000` rejects sync routes).
- **Docs sync:** Update `README.md`, `PROJECT.md`, and `IMPLEMENTATION_PLAN.md` upon implementation.

### 12.8 Phased Delivery
1. **Phase A:** Migration `005`, `src/store/sync.go`, `src/nuvio/`, `src/jellyfin/` `UserData` helpers + tests.
2. **Phase B:** `src/syncer/` engine + `TokenManager` + `main.go` wiring + tests.
3. **Phase C:** Admin API/UI card + `admin_test.go` + docs updates.
4. **Phase D (Optional Follow-up):** Library/Favorites sync, opt-in auto-add to Nuvio library for unknown-title progress, `watchState.pull` endpoint for AIOStreams, and additional providers (Stremio/Trakt/Simkl) behind the same `src/syncer` interface.

### 12.9 Open Decisions (Confirm Before Coding)
1. **Default direction:** `nuvio_to_jellyfin` (safest default) or `bidirectional`?
2. **v1 scope:** Watched + resume progress only (recommended), or also Nuvio library ↔ Jellyfin Favorites?
3. **Unknown-title progress push (Jellyfin → Nuvio):** Skip & report count (recommended), or auto-add the title to Nuvio's library first?
4. **Self-hosted Supabase fields:** Expose optional `API Base URL` + `Anon Key` under an Advanced section, or target `https://api.nuvio.tv` only at first?
