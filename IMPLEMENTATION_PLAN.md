# FinRelay — Implementation Plan & As-Built Record

This document is the authoritative architectural blueprint, as-built record, variations log, and future roadmap for **FinRelay** — a self-hosted, multi-user Jellyfin-to-Stremio addon bridge built to run cleanly alongside **AIOStreams** and standalone Stremio clients.

> **Current Status (`v0.1.0` — Phases 0–6 & 10 Complete):** **Phases 0–5 (v1 + Hardening), Phase 6 (Watch-State Sync Ecosystem: 6A–6D), and Phase 10 (Seerr Media Request Integration: 10A–10C) are implemented and verified** (`go vet ./...`, `go build`, `go test -count=1 ./...` across all 12 test packages). Remaining future phases are **Phases 7–9** in [Section 10](#10-phased-implementation-roadmap).

---

## 1. Problem Statement & Lessons from `stremio-jellyfin-bridge`

We reviewed the reference fork (`stremio-jellyfin-bridge`) to keep proven Jellyfin/Stremio protocol insights while replacing single-user and security anti-patterns from scratch.

### Kept / Adapted Patterns
- **Strict ID & Episode Verification:** Double-checking returned `ProviderIds` and exact `ParentIndexNumber` (season) + `IndexNumber` (episode) prevents mismatched streams.
- **Image Header Sanitization:** Stripping Jellyfin's `Content-Disposition: attachment` header on proxied images and subtitles fixes inline rendering in Stremio clients.
- **Subtitle Language Normalization:** Mapping Jellyfin subtitle fields (`Language`, `DisplayLanguage`, `Title`) to 3-letter ISO-639-2 codes (`eng`, `spa`, `fre`, etc.) ensures clean track display.
- **Optional Catalog Visibility:** Allowing users to hide Jellyfin Discover/Home catalog rows while keeping stream and search lookup active fits AIOStreams setups backed by Cinemeta/TMDb/AIOMetadata.

### Limitations Solved by FinRelay
| Area | `stremio-jellyfin-bridge` | FinRelay (As Built) |
| :--- | :--- | :--- |
| **Users & Auth** | Single global `JELLYFIN_API_KEY` + one username in `.env` | Multi-user; per-user `AuthenticateByName`, AES-256-GCM encrypted `AccessToken` + stable per-user `DeviceId` (`finrelay-<user-uuid>`) |
| **Manifests** | Single static `/manifest.json` | Two opaque, rotatable manifest tokens per user: **Manifest Proxied** + **Manifest Direct** (independently rotatable; Direct persistently disableable) |
| **Playback Logging** | No session reporting; shared API key | Active per-user Jellyfin reporting (`Playing` / `Progress` / `Stopped`) via Range-coalesced proxy tracking **and** AIOStreams `watch_state` v2 push |
| **Delivery Modes** | Mixed (proxied images, direct streams/subs leaking `api_key`) | Strictly token-bound **Proxied** vs. **Direct** manifests; zero credential leakage on Proxied tokens, and `/proxy/*` blocked (`404`) on Direct tokens |
| **Proxy Security** | Open `?url=` proxy (SSRF risk + API key in query) | Typed, zero-SSRF proxy routes (`/proxy/stream/...`, `/proxy/image/...`, `/proxy/subtitles/...`) + same-origin redirect guard |
| **Media Sources** | Hardcoded `MediaSources[0]`, bare stream titles | Emits **all** `MediaSources` (skipping MKV cover art, preferring `IsDefault` audio) with AIOStreams `StreamParser`-friendly `behaviorHints` |
| **ID Support** | `jf:` and `tt` only | `jf:`, `tt`, `tmdb:`, and `tvdb:` backed by a singleflight, stale-while-revalidate per-user `ProviderIds` index |
| **Networking** | `network_mode: host` + `local-ip.medicmobile.org` HTTPS hack | Standard Docker bridge network alongside AIOStreams; single Jellyfin Server URL, global **Delivery URL**, and explicit `FINRELAY_TRUSTED_PROXIES` |
| **Management** | Manual `.env` edits + container restarts | Isolated Admin Dashboard (`:7001`) backed by SQLite WAL with CSRF, rate limiting, Lookup Tester, live sessions, and password management |
| **Stremio Protocol** | Patched `stremio-addon-sdk` via `patch-package` | Native Go `net/http` JSON handlers (zero patches, zero external SDKs) |

---

## 2. Technology Stack (Finalized)

We evaluated **Go**, **Node.js (TypeScript)**, and **Python** against FinRelay's workload (concurrent HTTP `Range` streaming, stateful playback coordination, dual-port isolation, minimal NAS/Docker footprint, embedded UI, and future HLS/FFmpeg readiness).

| Criterion | **Go (Selected)** | **Node.js (TypeScript)** | **Python (FastAPI / aiohttp)** |
| :--- | :--- | :--- | :--- |
| **Video Streaming & Range Proxy** | **Excellent.** Stdlib `net/http` + pooled `64 KiB` `io.CopyBuffer` gives constant memory and instant `context.Context` disconnect cancellation. | **Good, with caveats.** Backpressure & aborted socket cleanup require care; higher baseline RAM. | **Fair.** Higher CPU per MB/s in async streaming; subtler disconnect behavior under heavy seeking. |
| **Dual-Port Isolation** | **Trivial.** Two `http.Server` instances sharing core services with ordered graceful shutdown. | **Easy.** Two HTTP servers in one process. | **Moderate.** Two ASGI servers in one loop or two processes. |
| **Admin Dashboard Packaging** | **Excellent.** `go:embed` bundles templates, CSS, JS, and PNG into a single static binary. | **Good.** Ships full `node_modules`. | **Good.** Bundled templates/static assets. |
| **Docker Footprint** | **Tiny** static binary on `alpine:3.21` (non-root UID/GID `10001`). | **Medium** Node runtime + deps. | **Medium** Python runtime + deps. |
| **SQLite Persistence** | **Excellent.** Pure-Go `modernc.org/sqlite` (zero CGO). | **Good.** Native addon or `node:sqlite`. | **Excellent.** Built-in `sqlite3`. |
| **Future HLS / FFmpeg** | **Excellent.** Streaming playlist transforms + `exec.CommandContext` process cleanup. | **Good.** Works well with stream transforms. | **Good.** Slightly higher per-segment overhead. |

### Implemented Stack
- **Language & Stdlib:** Go **`1.26.0`** (`net/http`, `html/template`, `embed`, `log/slog`, `crypto/aes`, `crypto/sha256`, `net/netip`).
- **External Dependencies (2 direct, zero CGO):**
  - `modernc.org/sqlite v1.64.0` — pure-Go SQLite (WAL mode, `foreign_keys=ON`)
  - `golang.org/x/crypto v0.62.0` — `argon2id` admin password hashing
- **Admin Dashboard UI:** Server-rendered Go `html/template` + minimal vanilla `static/app.js` and `static/style.css` + embedded 256×256 `logo.png` via `go:embed` (zero Node build stage, strict CSP with no `unsafe-inline`).
- **Versioning:** Root `VERSION` (`0.1.0`) embedded via `//go:embed VERSION`, overridable with `-ldflags "-X main.version=..."`.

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
                                 │      ├── GET       /{token}/watch_state/pull.json         │
                                 │      ├── GET|HEAD  /{token}/seerr/request/... & confirm   │
                                 │      └── GET|HEAD  /{proxiedToken}/proxy/{stream|sub|img} │
                                 │                         │                                 │
                                 │                         ▼                                 │
                                 │               Core Domain Services                        │
                                 │   (DeliveryCache [30s TTL + async last_seen],             │
                                 │    Jellyfin Client [same-origin redirects],               │
                                 │    Resolver [singleflight + 3x SWR ProviderIds index],    │
                                 │    Playback Tracker [Range coalescing + watch_state v2],  │
                                 │    Zero-SSRF Proxy [64 KiB sync.Pool],                    │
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

Every user receives **two independent, cryptographically isolated manifest URLs** sharing one Jellyfin account, `AccessToken`, `DeviceId`, and feature configuration:

1. **Manifest Proxied** (`/{manifest_token}/manifest.json`)
   ```text
   AIOStreams / Client ──(manifest, catalog, meta, stream, subs, images, video)──► FinRelay (:7000) ──► Jellyfin
                                                                                        │
                                                              (Playing / Progress / Stopped) ─────────► Jellyfin
   ```
   - Strictly bound to **Proxied Mode** (ignores `?mode=direct` and any legacy `delivery_mode` column).
   - All returned stream, subtitle, and image URLs point to FinRelay's `/proxy/...` endpoints; Jellyfin's URL and `AccessToken` never leave FinRelay.
   - Tracks playback via byte-stream consumption **and** AIOStreams `watch_state` v2 push events.
   - Manifest identity: `id = "org.finrelay.user.<short>"`, `name = "FinRelay · <ServerName>"`.

2. **Manifest Direct** (`/{direct_manifest_token}/manifest.json`)
   ```text
   AIOStreams / Client ──(manifest, catalog, meta, stream list, sub list, watch_state)──► FinRelay (:7000) ──► Jellyfin
   AIOStreams / Client ──(video stream, subtitles, artwork)──────────────────────────────────────────────────► Jellyfin
   ```
   - Strictly bound to **Direct Mode** and **blocked (`404`) from all `/proxy/*` routes** via explicit `withProxiedUser` route wrapping.
   - Returns direct Jellyfin URLs built from `jellyfin_servers.url` with the user's `AccessToken`, `DeviceId`, and `PlaySessionId`.
   - Can be rotated independently or **persistently disabled** (returns `404` across restarts; re-generatable from `user_edit.html` or `POST /api/users/{id}/direct-token`).
   - Manifest identity: `id = "org.finrelay.user.<short>.direct"`, `name = "FinRelay · <ServerName> (Direct)"`, allowing side-by-side installation for **AIOStreams Variants** (e.g., Proxied outside vs. Direct on home LAN).

### 3.3 URL Resolution & Trusted Proxy Rules
| Setting | Scope | Purpose | Precedence / Rules |
| :--- | :--- | :--- | :--- |
| `jellyfin_servers.url` | Jellyfin Server | Single HTTP/HTTPS server URL used for Jellyfin API/proxy calls and **Manifest Direct** URLs | Validated via `store.NormalizeBaseURL` (no trailing slash, whitespace, userinfo, query, or fragment) |
| `default_delivery_base_url` (**Delivery URL**) | Global Setting (optional) | Base URL for Dashboard manifest links and **Manifest Proxied** `/proxy/...` URLs | Global `Delivery URL` > sanitized `X-Forwarded-Proto` + `X-Forwarded-Host` (**only when `r.RemoteAddr` matches `FINRELAY_TRUSTED_PROXIES`**) > request `Host` / TLS. Dashboard defaults to `http://<os.Hostname()>:<deliveryPort>` (`hostname: finrelay` in Compose; fallback `127.0.0.1`). |
| `FINRELAY_TRUSTED_PROXIES` | Env Var (optional) | Comma-separated reverse-proxy IPs/CIDRs allowed to supply `X-Forwarded-*` headers | Empty by default (**fail closed**). Gates `ResolveDeliveryBaseURLTrusted`, `Secure` session cookie detection, and right-to-left `X-Forwarded-For` parsing in auth rate limiting. |

---

## 4. Data Model & Security Design

### 4.1 SQLite Schema (`/data/finrelay.db`, WAL mode, `foreign_keys=ON`, `SetMaxOpenConns(1)`)

Embedded migrations under `src/store/migrations/` run atomically on startup and are recorded in `schema_migrations`:
- `001_init.sql` — initial tables & default `app_settings` rows
- `002_enable_images.sql` — adds `users.enable_images` (default `1`)
- `003_single_server_url.sql` — renames `jellyfin_servers.internal_url` → `url` and drops `public_url`
- `004_dual_manifest_tokens.sql` — adds nullable uniquely-indexed `users.direct_manifest_token_enc` and `users.direct_manifest_token_hash` (backfilled **once** on legacy upgrades using the `migration_004_direct_tokens_backfilled=1` sentinel in `app_settings`, so explicitly disabled Direct tokens stay disabled across restarts)
- `005_watch_sync.sql` — creates `user_sync_configs` and `user_sync_state` for per-user Nuvio ↔ Jellyfin polled watch-state sync (see [Section 12.2](#122-database-schema-srcstoremigrations005_watch_syncsql--srcstoresyncgo))
- `006_seerr.sql` — creates `seerr_servers` and adds `users.seerr_enabled` / `users.seerr_user_id` for per-user Seerr missing-media requests (see [Section 13.5](#135-database-schema-srcstoremigrations006_seerrsql--srcstoreseerrgo))
- `007_seerr_manifest.sql` — adds `users.seerr_separate_manifest`, `users.seerr_manifest_token_enc`, and `users.seerr_manifest_token_hash` (partial unique index) for optional isolated Seerr request manifests
- `008_enable_meta.sql` — adds `users.enable_meta` (default `1`) governing `/meta`, catalog metadata fields, and `/proxy/image/*` alongside legacy `users.enable_images`

#### Tables
1. **`admin_accounts`**
   - `id` (PK), `username` (UNIQUE), `password_hash` (`argon2id` PHC format), `created_at`, `updated_at`
   - Initial setup uses atomic `CreateFirstAdminAccount` transaction (prevents concurrent double-setup races).
2. **`admin_sessions`**
   - `token_hash` (PK, SHA-256 of cookie token), `admin_id` (FK → `admin_accounts.id` `ON DELETE CASCADE`), `expires_at`, `created_at`
   - Indexes: `idx_admin_sessions_admin_id`, `idx_admin_sessions_expires_at`
3. **`jellyfin_servers`**
   - `id` (PK), `name`, `url` (HTTP/HTTPS), `is_default` (`0|1`), `created_at`, `updated_at`
   - Partial unique index: `idx_jellyfin_servers_single_default` (`WHERE is_default = 1`)
4. **`users`** (FinRelay User ↔ Jellyfin Account ↔ Dual Manifest Tokens)
   - `id` (PK, UUID — generated before onboarding auth so `jellyfin_device_id = "finrelay-" + id` matches the exact `DeviceId` sent to `AuthenticateByName`)
   - `server_id` (FK → `jellyfin_servers.id` `ON DELETE RESTRICT`)
   - `display_name`, `jellyfin_username`, `jellyfin_user_id`
   - `jellyfin_access_token_enc` (AES-256-GCM `v1:...`)
   - `jellyfin_device_id` (UNIQUE, `finrelay-<user-uuid>`)
   - `auth_status` (`active` | `expired` | `error`)
   - `manifest_token_enc`, `manifest_token_hash` (UNIQUE — strictly bound to **Proxied Mode**)
   - `direct_manifest_token_enc`, `direct_manifest_token_hash` (nullable UNIQUE partial index `WHERE IS NOT NULL` — strictly bound to **Direct Mode**; null when disabled)
   - `show_catalog`, `enable_search`, `enable_subtitles`, `enable_meta`, `enable_images` (`0|1`, all default `1`; UI writes `enable_meta` and syncs `enable_images = enable_meta`, while JSON API keeps optional `enable_images` override)
   - `stream_name_prefix` (optional; defaults to `"FinRelay"`)
   - `enabled` (`0|1` — disabling fails closed on **both** tokens and stops active playback)
   - `last_seen_at`, `created_at`, `updated_at`
   - *Legacy retained SQLite columns (unused by UI/routing/API DTOs, kept for non-destructive upgrades):* `delivery_mode`, `delivery_base_url_override`, `direct_jellyfin_url_override`, `allowed_library_ids`
5. **`app_settings`** (key-value store)
   - `default_delivery_base_url` (**Delivery URL**, default `""`)
   - `catalog_sort` (`date_created` | `title` | `release_date`, default `date_created` — Recently Added)
   - `playback_heartbeat_seconds` (default `10`, range `1–300`)
   - `playback_stop_grace_seconds` (default `30`, range `0–600`)
   - `log_level` (`debug` | `info` | `warn` | `error`, default `info`)
   - `migration_004_direct_tokens_backfilled` (`"1"` once one-time backfill completes)
   - *Legacy retained key (unused in UI):* `default_delivery_mode`

### 4.2 Credential & Token Security
- **Master Key (`FINRELAY_SECRET_KEY`):** 32-byte hex or base64 key. If omitted, generated cryptographically on first boot and written atomically to `${FINRELAY_DATA_DIR}/master.key` (`0600` on non-Windows).
- **Encryption at Rest:** AES-256-GCM (`v1:`) for `jellyfin_access_token_enc`, `manifest_token_enc`, and `direct_manifest_token_enc`. Excluded from JSON (`json:"-"`) and `User.LogValue()`.
- **Zero Plaintext Password Storage:** Admin and user-onboarding forms discard Jellyfin passwords immediately after `POST {url}/Users/AuthenticateByName` (using `store.DeviceIDForUser(userID)` for both initial auth and re-auth). On any upstream `401`, FinRelay invalidates `DeliveryCache` + `Resolver`, marks `auth_status = 'expired'`, and fails closed (`401`).
- **Token Rotation & Revocation:** 32-byte URL-safe tokens matched by SHA-256 + constant-time comparison. Rotating **Manifest Proxied** immediately invalidates the old URL, evicts `DeliveryCache`/`Resolver`, and stops active playback via `Tracker.StopUser`. Rotating or disabling **Manifest Direct** invalidates only the Direct alias without interrupting active Proxied playback.
- **Log Redaction:** `redactDeliveryPath` masks the first path segment on non-`/health`, non-`/logo.png` routes; `redactAdminPath` redacts unknown paths on `:7001`.

---

## 5. Delivery Server & Stremio Protocol (Port `7000`)

All routes use `withCORS` (`Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: GET, HEAD, POST, OPTIONS`, `Access-Control-Allow-Headers: Content-Type, Range, If-Range, If-None-Match, If-Modified-Since`) and `requestLogger` (`X-Request-Id`, `DEBUG` logs).

Token-scoped routes resolve credentials through `DeliveryCache` (`30s` TTL for manifest tokens, server rows, Delivery URL, and Catalog Sort, invalidated immediately on admin mutations and `401`s) so concurrent poster/Range bursts do not contend on SQLite's single connection. `TouchLastSeenAsync` updates `users.last_seen_at` asynchronously at most once per minute (drained via `deliveryCache.Wait()` on shutdown). Proxy routes use an explicit `withProxiedUser` wrapper that rejects Direct tokens with `404` regardless of URL formatting. JSON responses use `SetEscapeHTML(false)` so `&` is not escaped to `\u0026`.

### 5.1 Stremio & Watch State Endpoints
1. **`GET /{token}/manifest.json`**
   - `id`: `org.finrelay.user.<short>` (Proxied) or `org.finrelay.user.<short>.direct` (Direct alias)
   - `name`: `FinRelay · <ServerName>` (falling back to `FinRelay`), with ` (Direct)` appended on the Direct alias
   - `version`: embedded `VERSION` (or `-ldflags` override)
   - `logo`: `{deliveryBase}/logo.png` when served over `https://`; falls back to `https://raw.githubusercontent.com/pradumnk-mahanta/finrelay/main/src/web/static/logo.png` on plain HTTP setups
   - `types`: `["movie", "series"]`
   - `idPrefixes`: `["jf:", "tt", "tmdb:", "tvdb:"]`
   - `resources`: `["catalog", "stream"]` (`"catalog"` only if `show_catalog || enable_search`, plus `meta` object resource scoped to `idPrefixes: ["jf:"]` when `enable_meta` is true so AIOStreams does not log `404` warnings on external `tt`/`tmdb:`/`tvdb:` titles absent from Jellyfin, plus `"subtitles"` if `enable_subtitles`, plus `watch_state` object resource for `movie`/`series`)
   - `watchState`: `{ "version": 2, "push": { "events": ["start", "pause", "stop", "played", "unplayed"] } }`
   - `catalogs`: one catalog per accessible Jellyfin `movies`/`tvshows` library view (`id: "finrelay-lib-<viewId>"`, `name: "<viewName>"`, falling back to `finrelay-movies` / `finrelay-series`). Marks `search` `isRequired: true` and `showInHome: false` when `show_catalog` is false and `enable_search` is true (omits `catalog` resource and emits `catalogs: []` when both are false).

2. **`GET /{token}/catalog/{type}/{id}.json` & `GET /{token}/catalog/{type}/{id}/{extra}.json`**
   - Reads raw final path segment from `r.URL.EscapedPath()` before `url.ParseQuery` so encoded `&` / `+` in search terms survive intact.
   - Queries `GetItems` scoped strictly to the user's Jellyfin permissions (`StartIndex=skip`, `Limit=100`, optional `ParentIDs` for library catalogs).
   - Emits `preferredStremioID`: validated via `resolver.ParseID` (`imdb` `tt...` → `tmdb:<id>` → `tvdb:<id>` → fallback `jf:<itemId>`).
   - Orders non-search catalogs according to Global Settings **Catalog Sort** (`DateCreated DESC` default, `SortName ASC`, or `PremiereDate DESC`); keeps search queries sorted alphabetically.
   - Strips `description`, `genres`, `releaseInfo`, `imdbRating`, and artwork when `enable_meta` is false (keeping minimal `id`, `type`, `name`, `posterShape`). Omits `poster`, `logo`, and `background` when `enable_images` is false.

3. **`GET /{token}/meta/{type}/{id}.json`**
   - Returns `404` (`{"meta":null}`) immediately when `enable_meta` is false (zero Jellyfin calls) and logs `404` misses (`meta_disabled`, `unsupported_type`, `not_found`, `unsupported_id`, `jellyfin_not_found`) at `debug` level without secrets.
   - Resolves `jf:`, `tt`, `tmdb:`, or `tvdb:` via `src/resolver`.
   - Populates runtime, release info, rating, genres, cast (up to 12), directors, writers, and artwork (when `enable_images` is true).
   - For `series`, populates `videos` with `<metaID>:<season>:<episode>` (or `jf:<episodeId>` if `metaID` is `jf:`) and episode thumbnails (when `enable_images` is true).

4. **`GET /{token}/stream/{type}/{id}.json`** *(never calls `POST /Sessions/Playing`)*
   - **ID Resolution:** `jf:` resolves directly; external IDs (`tt`, `tmdb:`, `tvdb:`) use a per-user paginated `Fields=ProviderIds` index cached in memory (`5m` TTL, `3×` stale-while-revalidate window = `15m`, `30s` miss-refresh grace, singleflight coalescing detached from caller cancellation, and `userGen` invalidation generation so stale in-flight scans cannot repopulate after invalidation). Episodes strictly match `ParentIndexNumber == season && IndexNumber == episode` (season `0` allowed).
   - **Media Sources:** Iterates over **all** `MediaSources` from `POST /Items/{itemId}/PlaybackInfo` (`AutoOpenLiveStream: false`). `ParseMediaSource` skips embedded MKV cover-art tracks (`mjpeg`, `png`, `bmp`, `gif`, `webp`, `tiff`) and prefers `IsDefault: true` audio tracks.
   - **AIOStreams-Targeted Formatting:**
     - `name`: `<prefix>\n<Resolution> <HDR>` (falls back to `<Container>` or `<prefix>`)
     - `description`: filename, tech summary (`Resolution • Codec • BitDepth • HDR • Audio • Container`), **audio line with regional-indicator flag emojis** (omitting ambiguous flags such as `tam`, `tel`, `cat`), plain-text `Subs:` line (no flags so AIOStreams never mistakes subtitle-only languages for audio), size (`📦`), bitrate, duration, and mode label (`Proxied`/`Direct`)
     - `behaviorHints`: `filename`, `folderName` (`<stem>.<missingProbedTags>` using `DDP` for EAC3 and atomic `DTS-HD.MA`/`DTS-X`), `videoSize`, `duration` (seconds), `bingeGroup`, `notWebReady`
     - `url`: `/proxy/stream/{itemId}/{mediaSourceId}` (**Manifest Proxied**) or `{srv.URL}/Videos/{itemId}/stream?static=true&mediaSourceId=...&api_key=...&DeviceId=...&PlaySessionId=...` (**Manifest Direct**)

5. **`GET /{token}/subtitles/{type}/{id}.json`**
   - Prefers `GetItem` (`Fields=...,MediaSources`) to avoid allocating unused `PlaySessionId`s, falling back to `GetPlaybackInfo` only when `MediaSources` is empty.
   - Emits text subtitle codecs (`srt`/`subrip`/`vtt`/`webvtt`/`ass`/`ssa`/`mov_text`); drops `.sub` (bitmap VobSub risk) and explicit bitmap codecs (`pgssub`, `dvdsub`, `dvbsub`, etc.).
   - Normalizes language to ISO-639-2 with `-forced` / `-sdh` ID suffixes.

6. **`POST /{token}/watch_state/push/{type}/{id}.json`** *(AIOStreams Watch State v2 push)*
   - `256 KiB` body limit; handles `start`, `pause`, `stop`, `played`, `unplayed`.
   - Ignores bulk `season`/`series` scopes, unknown events, duplicates (24h per-user event-ID dedupe), and non-Jellyfin IDs with `204 No Content` so AIOStreams never retries unrelated playback.
   - Resolves candidates preferring native `jf:` IDs, then shared `ids` map (`imdb` → `tmdb` → `tvdb`, handling AIOStreams' two-id-space case like Kitsu `videoId` with IMDb `metaId`), then `videoId`/path/`metaId`.
   - Releases event-ID dedupe on transient errors (`502`) or expired Jellyfin auth (`401`).

### 5.2 Proxy, Health & Static Delivery Endpoints (Zero SSRF)
All upstream HTTP clients (`jellyfin.Client` and `proxy.Service`) enforce `jellyfin.SameOriginRedirectPolicy(5)` (blocking cross-host redirects and `https → http` downgrades), pool `64 KiB` streaming buffers via `sync.Pool`, and drain up to `4 KiB` of non-2xx upstream bodies to preserve HTTP keep-alive connections:
1. **`GET|HEAD /{token}/proxy/stream/{itemId}/{mediaSourceId}`** — `withProxiedUser` only (`404` on Direct tokens); validates IDs (`[a-zA-Z0-9_-]`, ≤ 128 chars), forwards `Range`/`If-Range`/`If-Modified-Since`/`If-None-Match`, streams via pooled `64 KiB` `io.CopyBuffer` with request context cancellation, reports bytes to `playback.Tracker` (GET `200`/`206` only).
2. **`GET|HEAD /{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{streamIndex}.{ext}`** — `withProxiedUser` only; allowlists `srt`/`vtt` and `streamIndex` `0–9999`, strips `Content-Disposition`, streams via pooled `64 KiB` buffer.
3. **`GET|HEAD /{token}/proxy/image/{itemId}/{imageType}`** — `withProxiedUser` only; returns `404` when `!user.EnableMeta || !user.EnableImages`; allowlists `Primary`/`Backdrop`/`Logo`/`Thumb`/`Banner` and safe query params (`maxWidth`, `maxHeight`, `quality`, `tag`); **strips `Content-Disposition`**; defaults `Cache-Control: public, max-age=86400`.
4. **`GET /health`** — returns `{ "status": "ok"|"degraded", "version": "...", "db": "ok"|"error" }` (`503` if DB ping fails).
5. **`GET|HEAD /logo.png`** — serves the embedded 256×256 PNG brand icon (`Content-Type: image/png`, `Cache-Control: public, max-age=86400`).

---

## 6. Playback Tracking & Scrobbling

FinRelay coordinates both reporting paths inside `src/playback/tracker.go` (fully thread-safe under `t.mu` and verified under `go test -race`):

1. **Proxied Byte-Stream Tracking (works with any Stremio/Nuvio/web client on Manifest Proxied):**
   - Keyed per user; ignores `HEAD` and tiny probes until transferring **256 KiB** or staying open for **2s**.
   - **EOF / tail-probe guard:** Ignores short tail reads (`rangeStart >= 90%` of `totalBytes` and `reqBytes < 2 MiB`) so player container probes (MKV Cues / MP4 `moov`) never prematurely jump progress to ~100% or mark a title Played at minute 0.
   - Coalesces concurrent/sequential HTTP `Range` requests for the same `(user, itemId, mediaSourceId)` into one Jellyfin session.
   - Reports `POST /Sessions/Playing`, periodic `POST /Sessions/Playing/Progress` heartbeats (default `10s`), and `POST /Sessions/Playing/Stopped` after the stop grace window (default `30s`), on item switch, on user disable/delete/Proxied token rotation (`Tracker.StopUser`), or during graceful shutdown (15s drain in `main.go`, `stop_grace_period: 20s` in Compose).
2. **AIOStreams Watch State v2 Push (works for both Direct and Proxied Jellyfin-client playback in AIOStreams):**
   - Processes `start`, `pause`, `stop`, `played`, and `unplayed` with exact `positionMs` / `durationMs` timestamps.
   - Seamlessly merges in both directions: upgrades an active Proxied session in place, and lets a subsequent Proxied `BeginStream` adopt `MediaSourceID` onto an existing `watch_state` session without stopping it or overwriting exact player timestamps.
   - Synchronizes `startDone` before subsequent `Progress`/`Stopped` calls so rapid `start → stop` sequences never emit `Stopped` ahead of `Playing`.
   - Enforces a 4-hour idle safety timeout and surfaces `is_paused` and `source` (`proxy` vs. `watch_state`) in `/api/sessions` and the Overview page.
   - *Note:* Plain Stremio-protocol clients (e.g., Stremio / Nuvio using `manifest.json`) only send raw HTTP `Range` requests and do not emit `watch_state` events, so they require **Manifest Proxied** for live Jellyfin "Now Playing" tracking (or Phase 6 polled Nuvio ↔ Jellyfin sync for watched/resume history in Direct Mode).

---

## 7. Admin Dashboard & REST API (Port `7001`)

Isolated entirely on `FINRELAY_ADMIN_PORT` (`7001`), protected by `argon2id` password hashing, `HttpOnly`/`SameSite=Lax` (conditional `Secure` via `FINRELAY_TRUSTED_PROXIES`) session cookies, CSRF tokens (`X-CSRF-Token` / `csrf_token` + `Origin` check), `10/min` per-IP auth rate limiting (right-to-left `X-Forwarded-For` from trusted proxies only), and strict CSP (`default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'`).

### Web UI Pages (`src/web/templates/`)
1. **Setup / Login (`auth.html`)** — atomic one-time admin creation (`CreateFirstAdminAccount`; skipped when `FINRELAY_ADMIN_USER` / `FINRELAY_ADMIN_PASSWORD` bootstrap an account) and login.
2. **Overview (`overview.html`)** — DB health, version, Delivery port, server/user counts, and live auto-polling (`/api/sessions` every 5s) active playback sessions table (User, Title, Mode, Progress, Elapsed, Status: `Streaming`, `Playing`, `Paused`, `Grace Window`).
3. **Jellyfin Servers (`servers.html`)** — add/edit/delete servers with **Server Name**, **Server URL** (HTTP/HTTPS, validated via `store.NormalizeBaseURL`), default flag, and live **Test Connection** (`/System/Info/Public`).
4. **Users & Manifests (`users.html`, `user_edit.html`)**:
   - **Add User:** server selector (`Name (URL)`), Display Name, Jellyfin Username/Password (discarded immediately; auth uses `store.DeviceIDForUser(userID)`), optional Stream Name Prefix, and feature toggles (`Enable Metadata`, `Enable Subtitles`, `Enable Search`, `Enable Catalogs`) with SSL/HTTPS note.
   - **User Cards (`users.html`):** display **Manifest Proxied** and (when enabled) **Manifest Direct** with Copy buttons, status badges (`Re-auth Required`, `Auth Error`, `Disabled`), and action buttons (`Configure & Test`, `Rotate Token`, `Delete`).
   - **Configure & Test (`user_edit.html`):** **Manifests** card (`Manifest Proxied` Copy + Rotate; `Manifest Direct` Copy + Rotate + **Disable Direct Token**, or **Generate Direct Token** when disabled), **Catalog & Feature Settings** card (top-right `Enabled` pill toggle, Display Name, Stream Name Prefix, feature checkboxes + SSL note), **Built-In Stream & Subtitle Lookup Tester** (always previews Proxied output with host port rewritten to Delivery port), and **Re-authenticate Jellyfin** card.
5. **Global Settings (`settings.html`)** — **Delivery URL**, **Log Level** (live update), **Catalog Sort** (`Recently Added` / `Title (A-Z)` / `Release Date`), **Playback Heartbeat Interval**, **Playback Stop Grace Period**, and **Change Admin Password** card (verifies current password, enforces ≥ 8 chars, revokes all other sessions via `DeleteAdminSessionsByAdminID`, rotates cookie + CSRF token).
6. **Error Page (`error.html`)** — styled `404`/`500` views.

### Admin REST API (`src/server/admin.go`, `admin_api.go`)
- Public: `GET /api/status` (hides counts when unauthenticated), `POST /api/auth/login`
- Auth: `POST /api/auth/logout`, `POST /api/auth/password`
- Sessions: `GET /api/sessions`
- Servers: `GET|POST /api/servers`, `POST /api/servers/test`, `PUT|DELETE /api/servers/{id}`, `POST /api/servers/{id}/test`
- Users: `GET|POST /api/users`, `GET|PUT|DELETE /api/users/{id}` (clean dual-token DTO without dead legacy `delivery_mode`), `POST /api/users/{id}/rotate-token`, `POST|DELETE /api/users/{id}/direct-token`, `POST /api/users/{id}/reauth`, `POST /api/users/{id}/lookup`
- Settings: `GET|PUT /api/settings`

---

## 8. Future Transcoding Readiness

Although v1 focuses on Direct Play / Direct Stream, the codebase preserves clean seams for Phase 8 transcoding without refactoring core routing:
1. **Strategy Boundary:** `DirectPlayStrategy` (current `/Videos/{id}/stream?static=true`) can sit beside `JellyfinHLSStrategy` (`/Videos/{id}/master.m3u8` + proxied HLS playlist rewriting + `DELETE /Videos/ActiveEncodings` on session stop) or `LocalFFmpegStrategy`.
2. **Per-User Profile Extension:** Adding `allow_transcode`, `max_bitrate_bps`, or `prefer_codec` columns requires only an additive migration in `src/store/migrations/` without breaking existing manifests.

---

## 9. Actual Repository Layout

```text
finrelay/
├── main.go                                 # Entrypoint: embedded VERSION, config, store, DeliveryCache, dual HTTP servers, graceful shutdown
├── VERSION                                 # Single source of truth for app version (auto-bumped on main merges by CI)
├── go.mod / go.sum                         # Go 1.26.0, modernc.org/sqlite, golang.org/x/crypto
├── Dockerfile                              # Multi-stage cross-arch static Go build (alpine:3.21, non-root UID 10001)
├── docker-compose.yml                      # Example deployment (hostname: finrelay, PUID:PGID bind-mount note, stop_grace_period: 20s)
├── .dockerignore / .gitignore / .env.example
├── .vscode/launch.json                     # Local VS Code Go debug config (loads .env, sets debug log + ./data)
├── .github/workflows/docker-publish.yml    # Push to main only: go vet + go test -race, VERSION auto-bump, multi-arch GHCR publish
├── scripts/
│   └── generate_seerr_clips.sh             # Optional ffmpeg helper to generate custom Seerr MP4 status clips
├── src/
│   ├── config/
│   │   ├── config.go                       # FINRELAY_* env parsing (incl. FINRELAY_TRUSTED_PROXIES), validation, slog redaction
│   │   └── config_test.go
│   ├── crypto/
│   │   ├── crypto.go                       # Master key load/create (0600), v1: AES-256-GCM, SHA-256, argon2id, RedactToken
│   │   └── crypto_test.go
│   ├── store/
│   │   ├── store.go                        # SQLite WAL open, pragmas, migrations, one-time direct token backfill
│   │   ├── migrate.go                      # Embedded SQL migration runner (schema_migrations)
│   │   ├── migrations/
│   │   │   ├── 001_init.sql
│   │   │   ├── 002_enable_images.sql
│   │   │   ├── 003_single_server_url.sql
│   │   │   ├── 004_dual_manifest_tokens.sql
│   │   │   ├── 005_watch_sync.sql
│   │   │   ├── 006_seerr.sql
│   │   │   ├── 007_seerr_manifest.sql
│   │   │   └── 008_enable_meta.sql
│   │   ├── models.go                       # Structs, DeliveryMode/AuthStatus/CatalogSort enums, NormalizeBaseURL, LogValue redaction
│   │   ├── admin.go                        # Atomic CreateFirstAdminAccount, accounts, sessions, DeleteAdminSessionsByAdminID
│   │   ├── servers.go                      # Jellyfin server CRUD (single URL + partial unique default index)
│   │   ├── users.go                        # User CRUD, DeviceIDForUser, ResolveManifestToken, dual token rotation & sentinel backfill
│   │   ├── settings.go                     # App settings get/update (incl. CatalogSort & backfill sentinel)
│   │   ├── sync.go                         # Per-user Nuvio sync config & echo-suppression ledger CRUD
│   │   ├── seerr.go                        # Seerr server pairing & per-user Seerr access CRUD
│   │   ├── store_test.go                   # Migration idempotency, v2->v3 upgrade, dual token, disable persistence & atomic setup tests
│   │   └── phase6_10_test.go               # Migrations 005/006, sync/seerr encryption, redaction & cascade delete tests
│   ├── jellyfin/
│   │   ├── models.go                       # Jellyfin API payloads (incl. BitDepth, DateCreated & UserData)
│   │   ├── lang.go                         # ISO-639-2 mapping, pragmatic text subtitle filter, display names, audio flag emojis
│   │   ├── media.go                        # MediaInfo parsing (skips MKV cover art, prefers IsDefault audio, HDR/DV, codecs, duration)
│   │   ├── client.go                       # Per-user Jellyfin client, SameOriginRedirectPolicy, ProviderIds index, UserData & playback APIs
│   │   ├── jellyfin_test.go                # Mock Jellyfin tests incl. AnyProviderIdEquals fallback, cover art, default audio, redirects
│   │   └── watch_state_test.go             # GetUserWatchState & UpdateItemUserData tests
│   ├── nuvio/
│   │   ├── client.go                       # Nuvio Supabase Auth + RPC client (rotating refresh tokens, no p_offset)
│   │   └── client_test.go
│   ├── syncer/
│   │   ├── syncer.go                       # Per-user polled Nuvio <-> Jellyfin watch-state sync engine & TokenManager
│   │   └── syncer_test.go
│   ├── seerr/
│   │   ├── client.go                       # Per-user Seerr API client (X-Api-Key + X-Api-User, status & status4k)
│   │   ├── tmdb.go                         # Cached external-ID -> TMDb resolver (/3/find + verified Cinemeta/Seerr fallback)
│   │   ├── clips.go                        # Pure-Go faststart H.264 Baseline I_PCM status MP4 clips
│   │   ├── service.go                      # Availability checks, per-item dedupe/cooldown, hourly rate limiter
│   │   └── seerr_test.go
│   ├── resolver/
│   │   ├── resolver.go                     # ParseID (jf:, tt, tmdb:, tvdb:) + singleflight & 3x SWR ProviderIds index + userGen invalidation
│   │   └── resolver_test.go                # Caching, isolation, SWR, singleflight, cancellation & invalidation race tests
│   ├── stremio/
│   │   ├── types.go                        # Manifest (+Logo, WatchState push/pull), Catalog, Meta, Stream (+ExternalURL), Subtitles types
│   │   ├── urls.go                         # ResolveDeliveryBaseURLTrusted & Direct URL builders
│   │   ├── urls_test.go
│   │   └── handlers.go                     # Manifest, Catalog (+CatalogSort), Meta, Stream (+Seerr ErrNotFound hook), Subtitles, WatchStatePush/Pull
│   ├── proxy/
│   │   ├── proxy.go                        # Zero-SSRF 64 KiB sync.Pool proxies, SameOriginRedirectPolicy, error body draining
│   │   └── proxy_test.go                   # Range, HEAD, cancellation, Content-Disposition strip, cross-host redirect block
│   ├── playback/
│   │   ├── tracker.go                      # Range coalescing, EOF tail-probe guard, watch_state v2 merge, startDone ordering, IsItemActive, StopUser
│   │   └── tracker_test.go                 # Coalescing, grace, switch, tail probe, watch_state adoption, fast stop, StopUser, shutdown
│   ├── server/
│   │   ├── delivery.go                     # Delivery mux (:7000), withProxiedUser, /logo.png, watch_state pull, Seerr actions, CORS, token redaction
│   │   ├── delivery_cache.go               # 30s TTL hot-path DeliveryCache + async debounced last_seen_at writes
│   │   ├── admin.go                        # Admin mux (:7001), CSP, session/CSRF, trusted-proxy HTTPS check, defaultDeliveryHost()
│   │   ├── admin_api.go                    # Core /api/* JSON endpoints, password change, Lookup Tester, cache invalidation, StopUser
│   │   ├── admin_api_extensions.go         # Phase 6 & 10 Admin API endpoints (Nuvio sync & Seerr server/user config)
│   │   ├── admin_ui.go                     # Server-rendered page & form handlers (incl. Direct disable, password change, Seerr & Nuvio sync)
│   │   ├── ratelimit.go                    # Per-IP auth rate limiter (10/min) with trusted-proxy right-to-left X-Forwarded-For
│   │   ├── server_test.go                  # Dual-port isolation tests
│   │   ├── delivery_test.go                # Multi-user isolation, dual tokens, EnableImages, /logo.png, CatalogSort, subtitles, trusted proxies
│   │   ├── admin_test.go                   # Auth, CSRF, rate limit, DeviceId onboarding, password change, dual tokens, cache invalidation
│   │   ├── watch_state_test.go             # watch_state v2 Direct/Proxied lifecycle, dedupe, two-id-space tests
│   │   └── phase6_10_test.go               # watch_state/pull, Seerr actions/confirm/multi-user, and Admin Seerr/Nuvio API/UI tests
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
│           ├── users.html                  # Add User + user cards (Manifest Proxied & conditional Manifest Direct)
│           ├── user_edit.html              # Dual manifests (incl. Disable/Generate Direct), feature settings, lookup tester, re-auth
│           ├── settings.html               # Delivery URL, Log Level, Catalog Sort, heartbeat, stop grace, Change Admin Password
│           └── error.html                  # Styled error page
├── AGENTS.md
├── PROJECT.md
├── IMPLEMENTATION_PLAN.md
└── README.md
```

---

## 10. Phased Implementation Roadmap

### Completed Phases (v1 + Hardening — Complete)

#### [x] Phase 0 — Foundation & Bootstrap *(Complete)*
- Go module (`go.mod`), flat `main.go` + `src/` layout, structured JSON `log/slog` logging, embedded `VERSION` (`0.1.0`).
- `src/config` (`FINRELAY_*` env parsing, distinct port check, `FINRELAY_TRUSTED_PROXIES` CIDR parsing, `LogValue` redaction) + tests.
- `src/crypto` (atomic `0600` `master.key`, `v1:` AES-256-GCM, SHA-256 token hashing, `argon2id`, `RedactToken`) + tests.
- `src/store` (SQLite WAL, foreign keys, embedded migrations `001`–`004`, atomic first-run admin creation, one-time Direct token backfill sentinel) + tests.
- `Dockerfile`, `docker-compose.yml`, `.env.example`, `.vscode/launch.json`.

#### [x] Phase 1 — Jellyfin Per-User Client & ID Resolver *(Complete)*
- `src/jellyfin`: `GetPublicSystemInfo`, `AuthenticateByName`, `GetUserViews`, `GetItems` (multi-parent sort support for `DateCreated`, `PremiereDate`, `SortName`), `GetItem`, `GetEpisodes`, `GetProviderIDIndex`, `FindItemByProviderID` (fallback for stock Jellyfin), `GetPlaybackInfo`, `ReportPlaybackStart|Progress|Stopped`, `MarkItemPlayed|Unplayed`, `SameOriginRedirectPolicy`, `lang.go` (pragmatic text subtitles, ISO-639-2 + audio flag emojis), `media.go` (MKV cover-art skip, `IsDefault` audio preference, HDR/DV/codec/bitrate/duration parsing).
- `src/resolver`: `jf:`, `tt`, `tmdb:`, `tvdb:` (including season `0`), singleflight coalescing, 3× stale-while-revalidate `ProviderIds` index, and `userGen` invalidation generation.
- Full unit tests against mock `httptest` Jellyfin servers.

#### [x] Phase 2 — Stremio Delivery Server on `:7000` & Dual Manifests *(Complete)*
- Direct `net/http` Stremio endpoints (`manifest`, per-library `catalog` with configurable `CatalogSort`, `meta`, `stream`, `GetItem`-first `subtitles`, `watch_state/push`), `/health`, `/logo.png`, CORS, and `withProxiedUser` route isolation.
- Dual manifest tokens (**Manifest Proxied** + **Manifest Direct**) with independent rotation, persistent Direct disable support, and `.direct` / ` (Direct)` manifest identity.
- Hot-path `DeliveryCache` (`30s` TTL + async debounced `last_seen_at` writes) and validated `preferredStremioID`.
- Multi-user isolation, dual-token isolation, `EnableImages` gating, `CatalogSort`, AIOStreams `StreamParser` formatting, and trusted-proxy URL resolution tested in `src/server/delivery_test.go` and `src/stremio/urls_test.go`.

#### [x] Phase 3 — Zero-SSRF Proxy, Playback Tracking & `watch_state` v2 Push *(Complete)*
- `src/proxy`: `Range`/`206`/`HEAD`, pooled `64 KiB` `io.CopyBuffer`, request context cancellation, `SameOriginRedirectPolicy`, 4 KiB error body draining, `srt`/`vtt` allowlist, image type/query allowlist, `Content-Disposition` stripping.
- `src/playback`: Range coalescing, `256 KiB` / `2s` activation, EOF tail-probe guard (`>= 90%` & `< 2 MiB`), heartbeats, grace-windowed stop, item-switch stop, `StopUser` on disable/delete/Proxied rotation, shutdown flush, `watch_state` v2 dedupe, bidirectional `watch_state`↔proxy session merging, `startDone` race-free ordering, and 4h idle safety timeout.
- Tested in `src/proxy/proxy_test.go`, `src/playback/tracker_test.go`, and `src/server/watch_state_test.go`.

#### [x] Phase 4 — Isolated Admin Dashboard & REST API on `:7001` *(Complete)*
- Embedded Go `html/template` + vanilla JS/CSS UI (`auth`, `overview`, `servers`, `users`, `user_edit`, `settings`, `error`), session cookies, CSRF + `Origin` checks, `10/min` trusted-proxy-aware login rate limiting, strict CSP, and secret/path redaction.
- Single Server Name/URL management (with `NormalizeBaseURL` on `/api/servers/test`), consistent `DeviceId` onboarding, dual copyable/rotatable/disableable manifests, clean dual-token user DTO, built-in Proxied Lookup Tester, live sessions polling, live Log Level & Catalog Sort settings, and **Change Admin Password** (revoking all other sessions).
- Tested in `src/server/server_test.go` (port isolation) and `src/server/admin_test.go`.

#### [x] Phase 5 — AIOStreams Integration, Hardening & CI/CD Pipeline *(Complete)*
- Validated live against Jellyfin `12.4.0` + AIOStreams (HTTPS/SSL relay behavior, `JELLYFIN_IMAGE_DELIVERY=relay`, `ALLOW_PRIVATE_URLS`, AIOStreams Variants with `enable`/`disable presets[...]`).
- Completed full security & performance hardening pass (race-free `go test -race ./...`, `DeviceId` consistency, persistent Direct disable sentinel, playback EOF/merge/ordering fixes, redirect SSRF guard, resolver singleflight + SWR, `DeliveryCache`, `FINRELAY_TRUSTED_PROXIES`, admin password rotation, and `CatalogSort`).
- Multi-arch (`linux/amd64`, `linux/arm64`) GitHub Actions workflow publishing to GHCR on pushes/merges to `main` with `go vet`, `go test -race`, `VERSION` auto-increment, and `actions/checkout@v6` for SHA-256 Git repos.
- Synchronized documentation (`README.md`, `PROJECT.md`, `IMPLEMENTATION_PLAN.md`, `AGENTS.md`).

---

### Future Phases (Remaining Roadmap)

#### [x] Phase 6 — Watch-State Sync Ecosystem *(Complete)*
- **Nuvio ↔ Jellyfin Watch-State Sync (6A–6C):** Migration `005_watch_sync.sql`, `src/store/sync.go`, `src/nuvio/`, `src/jellyfin/` `UserData` scan/update, `src/syncer/` engine + `TokenManager` + `main.go` wiring, Admin API (`src/server/admin_api_extensions.go`), and **Nuvio Watch-State Sync** UI card on `user_edit.html` (defaulting to `nuvio_to_jellyfin`, skipping & reporting unknown-title progress pushes, optional self-hosted Supabase URL + anon key under Advanced).
- **AIOStreams `watchState.pull` Support (6D):** Declared `watchState.pull` in `manifest.json` and implemented `GET /{token}/watch_state/pull.json` (with `?since=` cursor filtering and series/season/episode grouping) without touching `/Sessions/Playing`.

#### [ ] Phase 7 — AIOStreams Marketplace Preset
- Contribute an official `finrelay.ts` preset (`FinRelayPreset` + `FinRelayStreamParser`) to `Viren070/AIOStreams` leveraging FinRelay's deterministic stream format (`filename`, `folderName`, `videoSize`, `duration`, audio flag labels, `Subs:` line) and `{baseUrl}/{token}/manifest.json` URL contract so self-hosters can configure FinRelay straight from the AIOStreams Marketplace UI.

#### [ ] Phase 8 — Transcoding & Advanced Media Delivery
- **Jellyfin-Delegated HLS Transcoding:** Opt-in per-user transcoding stream option (`JellyfinHLSStrategy`) with proxied HLS playlist/segment URL rewriting (keeping Jellyfin tokens hidden) and `DELETE /Videos/ActiveEncodings` cleanup on session stop.
- **Optional Local FFmpeg Remuxing / Transcoding:** Bounded FFmpeg worker pool (`exec.CommandContext` + hardware acceleration flags) when transcoding outside Jellyfin is desired.
- **Optional Redirect-Beacon Mode:** Lightweight `302` redirect start-detection option for Direct Mode without proxying video bytes.
- **Standalone Local Subtitles:** Optional IMDb-matched local subtitle folder support (inspired by `stremio-jellyfin-bridge`).

#### [ ] Phase 9 — Observability & Multi-Provider Sync Extensions
- **Prometheus Metrics & Webhooks:** Optional `/metrics` endpoint (on Admin/internal port) and webhook alerts (playback start/stop, Jellyfin/sync token expiry, upstream errors).
- **Multi-Provider Watch Sync:** Extend the Phase 6 `src/syncer` provider interface with additional targets (Stremio, Trakt, Simkl) and optional opt-in Nuvio library ↔ Jellyfin Favorites sync.

#### [x] Phase 10 — Seerr Media Request Integration *(Complete)*
- **Missing-Media Request Flow (10A–10C):** Migration `006_seerr.sql`, `src/store/seerr.go`, `src/seerr/` (`client.go`, `tmdb.go`, pure-Go faststart H.264 Baseline `I_PCM` `clips.go`, `service.go` with per-item dedupe, consistent split-`Range` cooldown outcomes, and hourly rate limit), `src/stremio` `ErrNotFound` hook, Delivery routes (`mp4_action` & CSRF-protected `external_url` confirm page), Admin API, per-server Seerr `<details>` config panel on `servers.html`, and **Seerr Media Requests** card on `user_edit.html`. See [Section 13](#13-phase-10-deep-dive-seerr-media-request-integration) (all decisions confirmed).

---

## 11. Variations from Original Plan (All Complete)

Every deliberate deviation made between the original blueprint and the finished v1 + hardening implementation is recorded below:

| # | Area | Original Plan | Implemented Variation | Why | Status |
| :--- | :--- | :--- | :--- | :--- | :--- |
| 1 | **Delivery Mode Selection & Dual Tokens** | Single manifest token + per-user `delivery_mode` toggle & `default_delivery_mode` setting | Removed mode selectors & dead `delivery_mode` API fields; **every user gets both `Manifest Proxied` and `Manifest Direct` tokens** (migration `004` + one-time `migration_004_direct_tokens_backfilled` sentinel). Primary token is strictly `proxied`; Direct token is strictly `direct`, blocked via `withProxiedUser` (`404`) from `/proxy/*`, emits `.direct` / ` (Direct)` identity, and can be persistently disabled (`Disable Direct Token` / `DELETE /api/users/{id}/direct-token`). | Eliminates duplicating Jellyfin accounts for AIOStreams Variants, prevents `?mode=direct` downgrades, and keeps least-privilege Direct revocation fail-closed across restarts. | **Complete** |
| 2 | **Jellyfin Server URLs** | Separate `internal_url` and optional `public_url` columns | Simplified to a **single `Server Name` + `Server URL`** (HTTP/HTTPS, validated via `store.NormalizeBaseURL` on CRUD & test endpoints) via migration `003_single_server_url.sql`. | Matches real deployments (including split-horizon DNS) and removes confusing dual-URL forms. | **Complete** |
| 3 | **URL Overrides, Default Host & Trusted Proxies** | Per-user URL overrides + unconditionally honoring `X-Forwarded-*` | Removed per-user URL overrides; renamed setting to **`Delivery URL`** (Dashboard defaults to `http://<os.Hostname()>:<deliveryPort>`, `hostname: finrelay` in Compose). Added opt-in **`FINRELAY_TRUSTED_PROXIES`** CIDR allowlist (empty = fail closed) gating `X-Forwarded-Proto`/`Host`, `Secure` cookies, and right-to-left `X-Forwarded-For` rate limiting. | Centralizes config, provides container-addressable defaults, and blocks reflected host injection & IP spoofing when exposed directly. | **Complete** |
| 4 | **Library Selection & Catalog Sort** | Per-user `allowed_library_ids` checkboxes + hardcoded `SortName ASC` | Removed library checkboxes and `/api/users/{id}/libraries`; library visibility follows Jellyfin permissions directly, with each accessible `movies`/`tvshows` view exposed as its own catalog (`finrelay-lib-<viewId>`). Added Global Setting **`Catalog Sort`** defaulting to **`DateCreated DESC`** (Recently Added), with `Title (A–Z)` and `Release Date` options (search remains alphabetical). | Prevents duplicate drifting permission configs and gives Stremio home rows the expected Recently Added order by default. | **Complete** |
| 5 | **Provider ID Lookup & Hot-Path Caching** | Direct `AnyProviderIdEquals` query + per-request SQLite lookups | Backed external IDs with a per-user paginated `Fields=ProviderIds` index (`5m` TTL, `3×` stale-while-revalidate = `15m`, `30s` miss-refresh grace, singleflight coalescing, and `userGen` invalidation). Added `DeliveryCache` (`30s` TTL for tokens/servers/settings + async debounced `last_seen_at` writes). | Stock Jellyfin (`12.4.0`) ignores `AnyProviderIdEquals`; singleflight + SWR eliminates thundering-herd library scans and `DeliveryCache` removes SQLite contention under poster/Range bursts. | **Complete** |
| 6 | **Metadata & Image Toggle & SSL Handling** | Always emit meta & image URLs | Added per-user `enable_images` (migration `002`, default `true`) and **Enable Metadata** `enable_meta` (migration `008`, default `true`). When `enable_meta` is off, `meta` is omitted from `manifest.json`, `/meta` and `/proxy/image/*` return `404`, and catalog previews strip descriptions/genres/release info/ratings/images. UI syncs `enable_images = enable_meta`, while JSON API keeps optional `enable_images` override. Added UI SSL hints and documented AIOStreams `JELLYFIN_IMAGE_DELIVERY=relay`. | Lets users rely on external metadata providers (e.g., AIOStreams/Cinemeta) and prevents mixed-content errors when HTTPS web UIs cannot fetch plain HTTP image hosts. | **Complete** |
| 7 | **Branding & Logo** | Plain manifest name, no logo endpoint | Manifest name is `FinRelay · <ServerName>` (` (Direct)` on Direct alias); Jellyfin `Client`/`Device` are `"FinRelay"`; embedded 256×256 PNG served at `GET|HEAD /logo.png` & `/static/logo.png`. `manifest.logo` uses `{deliveryBase}/logo.png` on HTTPS and falls back to `raw.githubusercontent.com/.../logo.png` on plain HTTP. | Clean identity inside AIOStreams/Stremio and works in HTTPS web UIs even on HTTP Docker networks. | **Complete** |
| 8 | **AIOStreams Stream & Media Parsing** | Basic `MediaSource` extraction + `PlaybackInfo` on `/subtitles` | Added `behaviorHints.duration` and `behaviorHints.folderName` (`<stem>.<missingProbedTags>`, `DDP`, `DTS-HD.MA`/`DTS-X`), `BitDepth`, audio-only flag emojis, `SetEscapeHTML(false)`, MKV embedded cover-art filtering, `IsDefault` audio track preference, validated `preferredStremioID`, and `GetItem`-first on `/subtitles`. | Produces accurate AIOStreams `StreamParser` metadata without allocating unused `PlaySessionId`s or tripping over cover-art/commentary tracks. | **Complete** |
| 9 | **Subtitle Codecs** | `srt`, `subrip`, `vtt`, `webvtt`, `ass`, `ssa`, `sub` | Keeps text formats `srt`, `subrip`, `vtt`, `webvtt`, `ass`, `ssa`, `mov_text` (Jellyfin converts embedded text tracks to `.srt` on demand); drops `.sub` (bitmap VobSub risk) and explicit bitmap codecs (`pgssub`, `dvdsub`, `dvbsub`). | Preserves real-world anime (`ass`/`ssa`) and MP4 (`mov_text`) subtitles while avoiding broken bitmap tracks. | **Complete** |
| 10 | **Watch State v2 Push & Playback Hardening** | Proxy-only playback tracking | Added AIOStreams `watch_state` v2 push (`POST /{token}/watch_state/push/{type}/{id}.json`) with 24h dedupe, two-id-space `ids` map resolution, bidirectional `watch_state`↔proxy session merging, EOF tail-probe guard (`>= 90%` & `< 2 MiB`), `startDone` ordering, `StopUser` on disable/delete/Proxied rotation, and 4h idle timeout. | Enables Jellyfin tracking even in Direct Mode (for Jellyfin-compatible AIOStreams clients) and prevents premature Played marks or stuck Jellyfin sessions. | **Complete** |
| 11 | **Proxy SSRF & Resource Hardening** | Default Go redirect policy + per-request 64 KiB buffer allocs | Added `SameOriginRedirectPolicy(5)` on `jellyfin.Client` and `proxy.Service`, `sync.Pool` for 64 KiB streaming buffers, and 4 KiB error body draining on non-2xx upstream responses. | Prevents cross-host redirect SSRF and HTTPS→HTTP downgrades, reduces GC churn, and preserves upstream keep-alive connections. | **Complete** |
| 12 | **Dashboard Frontend** | Go `html/template` + HTMX | Go `html/template` + minimal vanilla `static/app.js` + `static/style.css` with strict CSP (no `unsafe-inline`), zero third-party JS dependencies, pill toggles, uniform buttons, and 5s `/api/sessions` polling. | Zero external runtime dependency and strict CSP compliance. | **Complete** |
| 13 | **Admin Security, Onboarding & Password Management** | Basic auth + login cookie | Added atomic `CreateFirstAdminAccount`, `10/min` auth rate limiter, CSRF + `Origin` verification, `redactAdminPath`, unauthenticated `/api/status` hiding counts, consistent `DeviceIDForUser` during onboarding, Lookup Tester targeting Delivery port in Proxied mode, and **Change Admin Password** UI/API (revoking all other sessions). | Hardens admin surface, prevents duplicate Jellyfin devices on onboarding, and lets admins rotate passwords without manual DB edits. | **Complete** |
| 14 | **Repo Layout & Go Version** | `cmd/` + `internal/` on Go `1.23+` | `main.go` at repo root, packages under `src/`, co-located `*_test.go` files, Go `1.26.0`, `modernc.org/sqlite v1.64.0`, `golang.org/x/crypto v0.62.0`. | Matches user preference for flatter root/`src/` layout and current dependency requirements. | **Complete** |
| 15 | **CI/CD & Versioning** | Standard `actions/checkout@v4`, branch/tag builds | Root `VERSION` (`0.1.0`) via `//go:embed`, `Dockerfile` `ARG VERSION=""`, `actions/checkout@v6` (SHA-256 Git repos), `push` to `main` only running `go vet` + `go test -race`, auto patch bump, and multi-arch GHCR publish. | Fixes `main` appearing as Jellyfin device version, resolves SHA-256 repo checkouts, and keeps releases strictly on `main`. | **Complete** |
| 16 | **Docker Compose Runtime** | Fixed UID `10001`, default container hostname | Added `user: "${PUID:-10001}:${PGID:-10001}"` (documented for host bind mounts only, warning against overriding on fresh named volumes) and `hostname: finrelay`. | Simplifies host bind-mount permissions and makes `os.Hostname()` default to `finrelay` inside Docker. | **Complete** |
| 17 | **Original Pre-Phase-0 Decisions** | Open stack/UI/schema/Direct Mode questions | All resolved: Go selected, embedded templates + vanilla JS selected, multi-server schema retained, Direct Mode paired with dual tokens + `watch_state` v2 push (redirect-beacon deferred to Phase 8). | All v1 architectural decisions finalized and shipped. | **Complete** |

---

## 12. Phase 6 Deep Dive: Nuvio-Jellyfin Watch-State Sync

> **Status:** **Complete (Phase 6A–6D implemented and tested).** Built-in per-user watch-history and resume-progress sync between **Nuvio** and **Jellyfin** without an extra bridge container, based on the unofficial Supabase RPC contract documented in `rierarizzo/nuvio-aio-bridge` (`docs/nuvio-api.md` / `ARCHITECTURE.md`).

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
1. **Phase 6A:** Migration `005`, `src/store/sync.go`, `src/nuvio/`, `src/jellyfin/` `UserData` helpers + tests.
2. **Phase 6B:** `src/syncer/` engine + `TokenManager` + `main.go` wiring + tests.
3. **Phase 6C:** Admin API/UI card + `admin_test.go` + docs updates.
4. **Phase 6D:** AIOStreams `watchState.pull` endpoint (syncing Jellyfin Continue Watching / watched state back to AIOStreams). *(Library/Favorites sync, opt-in auto-add to Nuvio library for unknown-title progress, and additional providers such as Stremio/Trakt/Simkl extend the same `src/syncer` interface in Phase 9.)*

### 12.9 Finalized Decisions (Implemented)
1. **Default direction:** `nuvio_to_jellyfin` (safest default; `bidirectional` and `jellyfin_to_nuvio` also supported).
2. **v1 scope:** Watched + resume progress only (library/favorites sync deferred to Phase 9).
3. **Unknown-title progress push (Jellyfin → Nuvio):** Skipped and reported in `last_skipped_count` rather than modifying the user's Nuvio library.
4. **Self-hosted Supabase fields:** Exposed optional `API Base URL` + `Anon Key` under a collapsible Advanced section (defaulting to `https://api.nuvio.tv`).

---

## 13. Phase 10 Deep Dive: Seerr Media Request Integration

> **Status:** **Complete (Phase 10A–10C implemented and tested).** Independent of Phase 6. Integrates **Seerr** (unified Overseerr / Jellyseerr) so that when a requested movie or episode is **not present in Jellyfin**, FinRelay returns a clickable stream entry that submits the media request in Seerr using Seerr's default server/profile/root-folder settings directly from **Nuvio** (and Stremio/AIOStreams).

### 13.1 Core Goals & Guardrails
- **Zero false requests while browsing:** **Never** call `POST /api/v1/request` inside `GET /{token}/stream/{type}/{id}.json` or `GET /{token}/meta/{type}/{id}.json` (mirrors the *No False Playback Logging* invariant — clients fetch `/stream` automatically before a user clicks anything).
- **Per-user attribution (fail closed):** Every request submitted to Seerr MUST be attributed to — and permission/quota-checked against — the **specific FinRelay user** mapped to that manifest token (`X-Api-User: <seerrUserId>` + `userId: <seerrUserId>`), never silently falling back to Seerr owner/admin user `1`.
- **Zero secret leakage:** Seerr's base URL and API key (and optional TMDb key) stay strictly inside FinRelay's encrypted SQLite store. Stream/action URLs returned to Nuvio/AIOStreams contain only FinRelay's own URL and the user's opaque manifest token.
- **Zero SSRF:** Validate `mediaType` (`movie` | `series`), numeric `tmdbId`, and numeric `season` (`0–999`); build upstream Seerr requests solely from the DB-stored `seerr_servers.url` (validated via `store.NormalizeBaseURL`) with `jellyfin.SameOriginRedirectPolicy(5)`.
- **Respect Seerr defaults:** Omit `serverId`, `profileId`, `rootFolder`, and `languageProfileId` on `POST /api/v1/request` so Seerr automatically applies its default Radarr/Sonarr configuration.
- **Dual-port isolation:** All Seerr server/key configuration and user mapping routes live exclusively on Admin port `:7001`. Only the user-token-scoped action endpoint lives on Delivery port `:7000`.

### 13.2 Verified Seerr REST API Contract
Seerr supports two auth models:
1. **API Key + `X-Api-User` header (recommended default):** Encrypt one Seerr API key per configured Seerr instance (`X-Api-Key`). Every per-user request passes **`X-Api-User: <seerrUserId>`** (plus `"userId": <seerrUserId>` in the request body) so Seerr enforces that user's own permissions and quotas.
2. **Alternative (future/optional): Per-user session cookie (`POST /api/v1/auth/jellyfin`):** Exchanges Jellyfin username/password for a `connect.sid` cookie (avoids storing an admin Seerr API key, at the cost of handling cookie expiration and re-authentication).

Key endpoints used by FinRelay (`src/seerr/`):
- **`GET /api/v1/status`** — Admin **Test Connection** check (version, reachability).
- **`GET /api/v1/user/jellyfin/{jellyfinUserId}`** — auto-discovers the matching Seerr numeric `userId` from the FinRelay user's existing `jellyfin_user_id` (no manual mapping needed in standard setups; manual override remains available if needed).
- **`GET /api/v1/movie/{tmdbId}`** & **`GET /api/v1/tv/{tmdbId}`** — fetches title/year, external `imdbId` verification, and `mediaInfo.status`:
  - `1` (`UNKNOWN`) or `6` (`DELETED`) → **not requested**; emit clickable **Request on Seerr** entry.
  - `2` (`PENDING`) → already requested (awaiting approval); emit informational **Pending Approval** entry (or hide, configurable).
  - `3` (`PROCESSING`) → already requested (searching/downloading); emit informational **Requested / Processing** entry.
  - `4` (`PARTIALLY_AVAILABLE`, TV only) → inspect `mediaInfo.seasons[*].status` for the requested season number to decide whether to emit **Request Season N** vs. **Season N Pending/Processing**.
  - `5` (`AVAILABLE`) → Seerr considers it available (if still missing in Jellyfin, emit a non-requesting **Available — Pending Library Scan** notice or omit cleanly).
- **`POST /api/v1/request`** — submits request using Seerr's defaults (`is4k: false` default, configurable per server/user):
  - Movie: `{"mediaType":"movie","mediaId":<tmdbId>,"is4k":false,"userId":<seerrUserId>}`
  - TV: `{"mediaType":"tv","mediaId":<tmdbId>,"seasons":[<season>],"is4k":false,"userId":<seerrUserId>}` *(or `"seasons":"all"` when configured for full-series requests)*
  - `201 Created` → request submitted.
  - `409 Conflict` → treat idempotently as **Already Requested** (refresh status cleanly instead of failing).
- **`GET /api/v1/search?query={title}`** — fallback text search used only during IMDb → TMDb resolution when no TMDb key is configured (results must be strictly verified by `mediaType`, `year`, and matching `imdbId` via `GET /api/v1/{movie|tv}/{tmdbId}`).

### 13.3 External ID → TMDb ID Resolution (Critical for Nuvio / Cinemeta)
Nuvio and Cinemeta typically send **IMDb IDs** (`tt0133093`, `tt0903747:1:1`) rather than `tmdb:` IDs, while Seerr's status and request endpoints require a numeric **`tmdbId`**:
1. **`tmdb:<id>` (and `tmdb:<id>:S:E`):** Already numeric — zero external lookup.
2. **Optional TMDb API Key / Read Access Token (recommended, encrypted in SQLite):** `GET https://api.themoviedb.org/3/find/{external_id}?external_source=imdb_id|tvdb_id` — authoritative resolution for both IMDb and TVDb IDs (movies, series, and episodes).
3. **Zero-key fallback (IMDb only):** Fetch title + release year from Cinemeta (`https://v3-cinemeta.strem.io/meta/{movie|series}/{imdbId}.json`), search Seerr (`GET /api/v1/search`), fetch candidate `GET /api/v1/{movie|tv}/{tmdbId}`, and **require exact `imdbId` match** (fail closed — never emit a Request entry for an unverified match).
4. **Caching:** Cache `(kind, baseID, mediaType) -> tmdbID` in memory (plus negative cache TTL, e.g., `1h`) so browsing catalogs never hammers TMDb/Cinemeta/Seerr. `jf:` IDs are already in Jellyfin and never trigger Seerr lookups.

### 13.4 Nuvio & AIOStreams Click-to-Request Flow
When `s.resolver.Resolve(...)` returns `resolver.ErrNotFound` in `ServeStream` (and Seerr is enabled for both the server and user with a resolved `seerr_user_id` and verified `tmdbId`), FinRelay checks Seerr availability and appends an action entry instead of returning `{"streams":[]}`:

| Delivery Option | Stream Field | Behavior on Click (Nuvio / Stremio / AIOStreams) | Pros / Cons |
| :--- | :--- | :--- | :--- |
| **`mp4_action` (Recommended Default)** | `url: "{deliveryBase}/{token}/seerr/request/{movie\|series}/{tmdbId}[/{season}].mp4"` | Player opens a tiny embedded H.264/AAC MP4 feedback clip (`3–5s`, `faststart`, `Range`/`206` safe, `Cache-Control: no-store`): **`requested.mp4`**, **`already_requested.mp4`**, or **`failed.mp4`**. | Works inline on **Nuvio** (mobile, desktop, TV boxes — no browser redirect needed) and passes cleanly through **AIOStreams** (`url` streams work everywhere, including behind AIOStreams' Built-in Proxy). Requires probe/idempotency protection below. |
| **`external_url` (Optional Alternative)** | `externalUrl: "{deliveryBase}/{token}/seerr/confirm/{movie\|series}/{tmdbId}[/{season}]"` | Opens a lightweight FinRelay HTML confirmation page where the user clicks a CSRF-protected `POST` button (**Request in Seerr**). | Zero risk of accidental GET/prefetch triggers; shows rich status and season selector. Awkward on TV devices without a browser; some AIOStreams filters or older Nuvio builds ignore `externalUrl`-only streams. |

#### Probe, Prefetch & Duplicate-Request Protection (`mp4_action`)
Because players send `HEAD`, small initial probes, and multiple `Range` requests on video URLs:
- **`HEAD` requests never trigger Seerr requests** — serve MP4 headers (`Content-Type: video/mp4`, `Accept-Ranges: bytes`, `Content-Length`) only.
- **Per-`(userId, mediaType, tmdbId, season)` in-flight mutex + status re-check:** Before calling `POST /api/v1/request`, check cached/live Seerr status (`mediaInfo.status`) and return `already_requested.mp4` if already `PENDING`/`PROCESSING`/`PARTIALLY_AVAILABLE` (for that season)/`AVAILABLE`.
- **Short cooldown & per-user rate limit:** Prevent accidental double-taps, player retry loops, or spam (e.g., `10` new requests / hour per user, configurable; `60s` per-item cooldown).
- **Zero false `Playback` logging:** `/seerr/request/...` never attaches to `playback.Tracker` and never calls Jellyfin `/Sessions/Playing`.
- **Response caching:** `Cache-Control: no-store` on all `/seerr/*` action routes.
- **Reachability on dual-manifest setups (`Manifest Direct` + AIOStreams Variants):** Action URLs always point to **FinRelay** (never Seerr directly). On **Manifest Proxied**, AIOStreams' Built-in Proxy can wrap the `.mp4` action URL over HTTPS cleanly. On **Manifest Direct** (where AIOStreams' proxy is off), clients must be able to reach FinRelay's **Delivery URL** directly — if `Delivery URL` is plain HTTP, HTTPS web clients will block it (use HTTPS reverse proxy for `Delivery URL`, or omit `mp4_action` on HTTP-only Direct requests when desired).
- **AIOStreams filtering note:** Synthetic request entries carry `behaviorHints.notWebReady: false` and clear naming (e.g., `FinRelay · Seerr\nRequest Movie` / `Request S01` / `Pending Approval`). Document an AIOStreams filter note if users enforce strict `requiredResolutions` rules (they may need a Stream Expression exception for Seerr request entries).

### 13.5 Database Schema (`src/store/migrations/006_seerr.sql` + `src/store/seerr.go`)
1. **`seerr_servers`** (linked per Jellyfin server or global default; supports multi-server deployments cleanly):
   - `id` (PK), `jellyfin_server_id` (FK → `jellyfin_servers.id` `ON DELETE CASCADE`, nullable/unique for 1:1 pairing)
   - `name`, `url` (validated HTTP/HTTPS via `store.NormalizeBaseURL`)
   - `api_key_enc` (AES-256-GCM `v1:...`, excluded from JSON/logs)
   - `tmdb_api_key_enc` (nullable AES-256-GCM `v1:...` for authoritative `/3/find` ID conversion)
   - `enabled` (`0|1`), `action_mode` (`'mp4_action' | 'external_url'`, default `'mp4_action'`)
   - `tv_request_scope` (`'season' | 'all'`, default `'season'`)
   - `request_4k` (`0|1`, default `0`)
   - `show_existing_status` (`0|1`, default `1` — show Pending/Processing status entry vs. hiding)
   - `rate_limit_per_hour` (default `10`, range `1–120`)
   - `created_at`, `updated_at`
2. **Per-user columns on `users`** (additive):
   - `seerr_enabled` (`0|1`, default `0` — opt-in per user so admins explicitly grant request capability)
   - `seerr_user_id` (nullable integer — auto-discovered via `/api/v1/user/jellyfin/{jellyfinUserId}` with manual override option)
   - `seerr_separate_manifest` (`0|1`, default `0` — added by `007_seerr_manifest.sql`; when enabled, isolates Seerr into a dedicated stream-only manifest and removes Seerr streams from Proxied/Direct FinRelay manifests)
   - `seerr_manifest_token_enc`, `seerr_manifest_token_hash` (nullable unique partial index — added by `007_seerr_manifest.sql`; auto-generated on enable, independently rotatable via `POST /api/users/{id}/seerr-token`, strictly scoped to `manifest.json`, `stream`, and `/seerr/*` routes, failing closed with `404` when disabled or used on non-Seerr routes)
- All encrypted keys are omitted from JSON (`json:"-"`) and `LogValue()`.

### 13.6 Package Layout Additions
- **`src/seerr/`**:
  - `client.go` — stdlib `net/http` client with `SameOriginRedirectPolicy(5)`, `X-Api-Key` + `X-Api-User` injection, `GetStatus`, `GetUserByJellyfinID`, `GetMovie`, `GetTV`, `Search`, `CreateRequest` (`409` → idempotent already-requested), typed errors (`ErrUnauthorized`, `ErrConflict`, `ErrForbidden` for quota/permission denials)
  - `tmdb.go` — IMDb/TVDb → TMDb resolver (`tmdb:` passthrough → optional TMDb `/3/find` → verified Cinemeta+Seerr fallback) with TTL + negative cache and singleflight
  - `service.go` — availability check, per-user rate limiter, per-item in-flight dedupe/cooldown, stream entry builder (`BuildMissingStreamWithToken`), and embedded status MP4 clips (`embed` `assets/{requested,already_requested,failed}.mp4` + `http.ServeContent` for clean `HEAD`/`Range`/`206`)
  - `client_test.go`, `service_test.go` — full `httptest` mock tests
- **`src/stremio/handlers.go`**: Optional `Seerr *seerr.Service` hook invoked **only** on `resolver.ErrNotFound` inside `ServeStream` (when `!user.SeerrSeparateManifest`) and `ServeSeerrStream` (for dedicated Seerr manifests, returning empty `streams` for items already present in Jellyfin), plus `BuildSeerrManifest` / `ServeSeerrManifest`.
- **`src/server/delivery.go`**:
  - `GET|HEAD /{token}/seerr/request/{type}/{tmdbId}.mp4` & `/{season}.mp4` (`mp4_action`)
  - `GET|POST /{token}/seerr/confirm/{type}/{tmdbId}` & `/{season}` (`external_url` mode, CSRF-protected `POST` button)
  - Enforced via `ResolveManifestTokenWithKind` + `withSeerrActionUser` (when `seerr_separate_manifest` is enabled, only the Seerr token can access `/seerr/*`, and Seerr tokens get `404` on `/catalog`, `/meta`, `/subtitles`, `/watch_state`, and `/proxy/*`).
  - Masked in `redactDeliveryPath` (token segment redacted, safe numeric params only).
- **`src/server/admin.go`, `admin_api.go`, `admin_api_extensions.go`, `admin_ui.go` + `src/web/templates/`**:
  - Seerr server config section on **Settings** (or dedicated **Seerr** card under **Servers**): URL, API Key, optional TMDb API Key, **Test Connection**, Action Mode (`MP4 Action` / `External Confirm Page`), TV Request Scope (`Current Season` / `All Seasons`), Default 4K toggle, Show Existing Status toggle, Rate Limit/hr.
  - Per-user **Seerr Media Requests** card/toggle on **`user_edit.html`**: `Allow Requests` toggle, **Auto-Detect Seerr User** button (calls `/api/v1/user/jellyfin/{jellyfinUserId}`), optional manual `Seerr User ID` override, **Separate Seerr Manifest** toggle, and copyable/rotatable **Manifest Seerr** URL (also shown on `users.html` when active).
  - Admin REST routes (strictly on `:7001`): `GET|PUT|DELETE /api/servers/{id}/seerr`, `POST /api/servers/{id}/seerr/test`, `POST /api/users/{id}/seerr/detect-user`, `PUT /api/users/{id}/seerr`, `POST /api/users/{id}/seerr-token`.

### 13.7 Test Plan (`httptest` mocks, zero external deps)
- **`src/store/store_test.go`:** Migration `006`, encrypted `api_key_enc`/`tmdb_api_key_enc` round-trip, cascade delete on server removal, JSON/log redaction.
- **`src/seerr/client_test.go`:** `GetStatus`, `GetUserByJellyfinID`, `X-Api-Key` + `X-Api-User` headers asserted on every user-scoped call, `GetMovie`/`GetTV` status codes `1–6`, TV partial-season logic, `POST /api/v1/request` omitting server/profile/rootFolder so defaults apply, `409 Conflict` idempotency, `403` quota/permission error, cross-host redirect block.
- **`src/seerr/service_test.go`:** TMDb `/3/find` vs. Cinemeta+Seerr verified fallback (mismatch fails closed!), `HEAD` does not submit requests, concurrent `Range` requests on `.mp4` trigger **exactly one** `POST /api/v1/request`, per-user rate limit, zero false Jellyfin `Playing` calls.
- **`src/server/delivery_test.go`:** `ServeStream` does NOT call `POST /api/v1/request`, returns Request entry only on `resolver.ErrNotFound` when user has Seerr enabled, respects `Manifest Proxied` vs. `Manifest Direct`, rejects invalid IDs (`400`), returns `404` when Seerr disabled for user, multi-user isolation (User A's token always attributes Seerr requests to User A's `seerr_user_id`).
- **`src/server/admin_test.go`:** CSRF checks, zero API key leakage in HTML/JSON/logs, auto-detect user flow, dual-port isolation (`:7000` rejects Seerr admin routes).
- **Docs sync:** Update `README.md`, `PROJECT.md`, and `IMPLEMENTATION_PLAN.md` upon implementation.

### 13.8 Phased Delivery
1. **Phase 10A:** Migration `006`, `src/store/seerr.go`, `src/seerr/client.go`, `src/seerr/tmdb.go` + unit tests.
2. **Phase 10B:** Embedded status MP4 clips, `src/seerr/service.go` (dedupe, cooldown, rate limiter), `src/stremio` `ErrNotFound` hook, `src/server/delivery.go` routes + integration tests.
3. **Phase 10C:** Admin UI & REST API (server config, Test Connection, per-user toggle & Auto-Detect Seerr User) + `admin_test.go` + docs updates.

### 13.9 Finalized Decisions (Implemented)
1. **Auth model:** Encrypted per-server **Seerr API Key + `X-Api-User`** per user (with auto-discovery via `/api/v1/user/jellyfin/{jellyfinUserId}` and manual override).
2. **Click behavior default:** **`mp4_action`** inline pure-Go faststart MP4 clip, with **`external_url`** CSRF-protected confirmation page selectable per server.
3. **TV request scope default:** **Current Season** (`seasons: [N]`), with **All Seasons** (`seasons: "all"`) selectable per server.
4. **IMDb → TMDb resolution:** Supports **both** optional TMDb API key/read token (`/3/find`) and verified Cinemeta + Seerr fallback (strict `imdbId` verification).
5. **Already-requested titles:** Shows informational **Pending / Processing / Available** status entries by default (toggleable via `show_existing_status`).
6. **Manifest Direct reachability:** Emits Seerr action URLs pointing to FinRelay's **Delivery URL** using the active request's manifest token, with a UI hint when `Delivery URL` is unset.
