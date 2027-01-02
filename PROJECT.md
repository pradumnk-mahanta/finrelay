# PROJECT.md — FinRelay Project Guidelines

This document defines the architectural vision, core domain rules, security invariants, and engineering guidelines for **FinRelay**.

---

## 1. Mission & Scope

**FinRelay** is a self-hosted, multi-user bridge that exposes Jellyfin libraries as **Stremio addons**, designed first and foremost to run on the same Docker network as **AIOStreams** (and also work with direct Stremio clients).

### Core Goals
1. **Per-User Identity & Playback Attribution**
   - Every Stremio addon manifest belongs to a specific FinRelay user mapped to a specific Jellyfin user account.
   - Authentication to Jellyfin is strictly **per user** (via Jellyfin user authentication tokens — never a shared/admin Jellyfin API key).
   - Library visibility, parental controls, watched status, and playback sessions belong to each respective Jellyfin user (no duplicate library checkboxes in FinRelay).
2. **Dual Manifest Tokens Per User (Proxied & Direct)**
   - Every user automatically receives **two independent, rotatable manifest tokens** sharing one Jellyfin account and `DeviceId`:
     - **Manifest Proxied** (`/{manifest_token}/manifest.json`):
       `AIOStreams / Client -> FinRelay (results, metadata, images, subtitles, video stream) -> Jellyfin`
       Strictly bound to Proxied Mode. Jellyfin credentials never leave FinRelay, and FinRelay actively reports live playback sessions back to Jellyfin.
     - **Manifest Direct** (`/{direct_manifest_token}/manifest.json`):
       `AIOStreams / Client -> FinRelay (catalog, metadata, stream & subtitle listings, watch_state) -> Jellyfin`
       `AIOStreams / Client -> Jellyfin (video stream, subtitles, images)`
       Strictly bound to Direct Mode (blocked with `404` from `/proxy/*` routes) and exposes `.direct` / ` (Direct)` manifest identity so both can be installed side by side (e.g., via AIOStreams Variants).
3. **AIOStreams-First Networking & Marketplace Readiness**
   - Designed to sit on a shared Docker bridge network alongside AIOStreams (plain internal HTTP, no fragile local-IP wildcard HTTPS hacks).
   - Uses a single HTTP/HTTPS **Server URL** per Jellyfin server plus an optional global **Delivery URL** (defaulting to `os.Hostname():<deliveryPort>` in the Dashboard, matching `hostname: finrelay` in Compose, and deriving proxy links from sanitized `X-Forwarded-*`/`Host` headers when unset).
   - Emits deterministic stream metadata (`filename`, `folderName`, `videoSize`, `duration`, resolution, bit depth, video/audio codecs, HDR/DV, bitrate, audio flag labels, plain-text subtitle language list) tailored for AIOStreams' `StreamParser` / `FileParser` and a future official **AIOStreams Marketplace Preset** (`finrelay.ts`).
4. **Dual-Port Isolation (Delivery vs. Admin)**
   - **Delivery Port (default `7000`):** Serves only Stremio addon endpoints, AIOStreams `watch_state` v2 push, zero-SSRF proxy endpoints, `/health`, and `/logo.png`.
   - **Dashboard / Admin Port (default `7001`):** Serves the Web UI and Admin REST API for managing Jellyfin servers, users, credentials, manifest tokens, and global settings. Kept strictly isolated from the delivery exposure surface.
5. **Future-Ready for Transcoding**
   - v1 focuses on Direct Play / Direct Stream (no transcoding required).
   - Architecture preserves clean seams for future **Jellyfin-delegated HLS transcoding** (playlist rewriting + active encoding cleanup) and optional **local remuxing/transcoding**.

### Explicit Non-Goals (v1)
- Replacing Jellyfin's web client or media manager.
- Using a single global Jellyfin admin API key.
- Automatic LAN HTTPS certificate hacks (`local-ip.medicmobile.org` / `network_mode: host`) or self-signed TLS certificates inside FinRelay; TLS termination belongs to a standard reverse proxy (NPMplus, Caddy, Traefik, Nginx) or AIOStreams' relay (`JELLYFIN_IMAGE_DELIVERY=relay`).
- On-the-fly video transcoding in v1 (planned for Phase 8).

---

## 2. Domain Architecture & Key Invariants

### 2.1 Stremio Protocol & Delivery Endpoints
- Implemented directly on Go `net/http` — **no** `stremio-addon-sdk` or monkey-patches.
- Public non-secret endpoints:
  - `GET /health` — DB and version healthcheck (`503` if DB unreachable)
  - `GET|HEAD /logo.png` — embedded 256×256 PNG brand icon (`manifest.logo` uses `{deliveryBase}/logo.png` on HTTPS, falling back to `https://raw.githubusercontent.com/pradumnk-mahanta/finrelay/main/src/web/static/logo.png` on plain HTTP setups)
- Token-scoped delivery endpoints (bound strictly to the matched token's mode):
  - `GET /{token}/manifest.json` (`FinRelay · <ServerName>`, plus ` (Direct)` / `.direct` ID suffix on the Direct alias)
  - `GET /{token}/catalog/{type}/{id}.json` and `GET /{token}/catalog/{type}/{id}/{extra}.json` (one catalog per accessible Jellyfin `movies`/`tvshows` view)
  - `GET /{token}/meta/{type}/{id}.json`
  - `GET /{token}/stream/{type}/{id}.json`
  - `GET /{token}/subtitles/{type}/{id}.json` (text subtitle tracks — `srt`/`subrip`/`vtt`/`webvtt`/`ass`/`ssa`/`mov_text`, excluding `.sub` and bitmap codecs — ISO-639-2 normalized)
  - `POST /{token}/watch_state/push/{type}/{id}.json` (AIOStreams Watch State v2 push events)
  - `GET /{token}/watch_state/pull.json` (AIOStreams Watch State v2 pull — Jellyfin watched & Continue Watching progress)
  - `GET|HEAD /{token}/seerr/request/{type}/{tmdbId}[/{season}].mp4` & `GET|POST /{token}/seerr/confirm/{type}/{tmdbId}[/{season}]` (Seerr missing-media request actions — zero false requests during `/stream`, strictly attributed via `X-Api-User`)
- CORS headers (`Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: GET, HEAD, POST, OPTIONS`) are applied across delivery routes; JSON responses use `SetEscapeHTML(false)`.
- Supported ID prefixes:
  - `jf:` — native Jellyfin item IDs
  - `tt` — IMDb IDs (`tt1234567`, `tt1234567:season:episode`)
  - `tmdb:` — TMDb IDs (`tmdb:12345`, `tmdb:12345:season:episode`)
  - `tvdb:` — TVDb IDs (`tvdb:12345:season:episode`)
- Because stock Jellyfin ignores `AnyProviderIdEquals`, `src/resolver` backs external ID resolution with a cached per-user paginated `Fields=ProviderIds` index (trying `AnyProviderIdEquals` first as a fast path).
- Per-user feature toggles control **Enable Metadata** (`enable_meta` — gates the `meta` resource [declared in `manifest.json` with `idPrefixes: ["jf:"]` so aggregators like AIOStreams don't log `404` warnings on non-Jellyfin external IDs; `/meta` itself still resolves all prefixes], catalog descriptions/genres/release info/ratings/images, and `/proxy/image/*`), **Enable Subtitles** (`enable_subtitles`), **Enable Search** (`enable_search`), and **Enable Catalogs** (`show_catalog` — shows library rows on Home/Discover; with Search on and Catalogs off, catalogs emit `search` `isRequired: true` and `showInHome: false`). Legacy `enable_images` is kept in sync on UI saves and still honored if explicitly overridden via the JSON API.

### 2.2 Jellyfin Per-User Authentication
- Authenticate each user against Jellyfin via `POST /Users/AuthenticateByName`.
- Assign each user mapping a **stable, unique `DeviceId`** (`finrelay-<user-uuid>`) and send `Authorization: MediaBrowser Client="FinRelay", Device="FinRelay", DeviceId="...", Version="...", Token="..."` on every upstream Jellyfin request.
- Persist the Jellyfin `AccessToken` (and both manifest tokens) encrypted at rest with AES-256-GCM (`v1:`). Never store plaintext Jellyfin passwords. If Jellyfin returns `401 Unauthorized`, invalidate caches, mark `auth_status = 'expired'`, fail closed (`401`), and prompt re-authentication in the Dashboard.

### 2.3 Playback Logging & Scrobbling Rules
- **Never** report `POST /Sessions/Playing` inside `/stream/{type}/{id}.json` or `/meta/{type}/{id}.json`.
- **Byte-Stream Tracking (Manifest Proxied):**
  - Track active playback per user when actual media bytes exceed `256 KiB` or remain open for `2s` on `/proxy/stream/...`.
  - Coalesce concurrent HTTP `Range` requests for the same `(user, itemId, mediaSourceId)` into a single logical Jellyfin playback session.
  - Report `POST /Sessions/Playing` on start, periodic `POST /Sessions/Playing/Progress` heartbeats, and `POST /Sessions/Playing/Stopped` after the stop grace window, on item switch, or during graceful shutdown.
- **AIOStreams Watch State v2 Push (Proxied & Direct):**
  - Handle `start`, `pause`, `stop`, `played`, and `unplayed` with 24h per-user event-ID deduplication, two-id-space (`ids` map) resolution, in-place upgrade of active Proxied sessions, and a 4h idle safety timeout.
  - Note: Stremio-protocol clients (e.g., Stremio/Nuvio via `manifest.json`) only send raw `GET`/`Range` requests and do not emit `watch_state` events, so they require **Manifest Proxied** for Jellyfin "Now Playing" tracking.

### 2.4 Proxying Rules (Zero SSRF, Streaming First)
- **Never** implement an open proxy such as `/proxy?url=<arbitrary-url>`.
- Proxy routes are strictly restricted to **Manifest Proxied** tokens (Direct tokens receive `404`) and validate typed Jellyfin identifiers against the user's configured server URL:
  - `GET|HEAD /{token}/proxy/stream/{itemId}/{mediaSourceId}`
  - `GET|HEAD /{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{streamIndex}.{ext}` (`srt`/`vtt` only)
  - `GET|HEAD /{token}/proxy/image/{itemId}/{imageType}` (`Primary`/`Backdrop`/`Logo`/`Thumb`/`Banner`, `404` when `enable_meta` or `enable_images` is disabled)
- Video proxy requirements:
  - Constant-memory streaming (`64 KiB` `io.CopyBuffer`; never buffer payloads in memory or on disk).
  - Full HTTP `Range` / `206 Partial Content` / `HEAD` passthrough.
  - Immediate upstream request cancellation via `context.Context` on client disconnect.
- Image/subtitle proxy requirements:
  - Strip `Content-Disposition` so clients render artwork inline.
  - Pass through `Content-Type`, `ETag`, `Last-Modified`, and `Cache-Control` (defaulting `public, max-age=86400` on images).

### 2.5 Security & Privacy Invariants
- **Port Separation:** Admin API and Dashboard UI routes bind **only** to `:7001`; Stremio, `watch_state`, proxy, `/health`, and `/logo.png` routes bind **only** to `:7000`.
- **Encryption at Rest:** Encrypt Jellyfin `AccessToken`, `manifest_token`, and `direct_manifest_token` in SQLite with AES-256-GCM using `FINRELAY_SECRET_KEY` (or auto-generated `${FINRELAY_DATA_DIR}/master.key`, `0600`).
- **Token Mode Isolation:** Never accept `?mode=direct` on a Proxied token; never allow a Direct token on `/proxy/*`. Disabling a user immediately fails closed on **both** tokens.
- **No Secret Leakage:** Never log Jellyfin passwords, `AccessToken`s, `FINRELAY_SECRET_KEY`, admin passwords/session cookies, or full manifest tokens (`redactDeliveryPath` and `redactAdminPath` sanitize request logs).
- **Admin Hardening:** Salted `argon2id` password hashes, `HttpOnly`/`SameSite=Lax` (conditional `Secure`) session cookies, CSRF tokens + `Origin` verification, `10/min` per-IP auth rate limiting, strict CSP (no `unsafe-inline`), and unauthenticated `/api/status` hiding counts.

---

## 3. Implemented Stack & Architecture

See [IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md) for the full language comparison, schema details, and phased completion record.

- **Backend:** Go `1.26.0` (stdlib `net/http`, `html/template`, `embed`, `log/slog`).
- **Persistence:** Pure-Go SQLite (`modernc.org/sqlite v1.64.0`, WAL mode, `foreign_keys=ON`, embedded SQL migrations `001`–`007`).
- **Crypto:** Stdlib AES-256-GCM + SHA-256 + `golang.org/x/crypto v0.62.0` (`argon2id`).
- **Admin Dashboard:** Embedded Go `html/template` + vanilla `app.js` / `style.css` + 256×256 `logo.png` via `go:embed` (single static binary, zero Node build stage).
- **Versioning & CI:** Single root `VERSION` file (`//go:embed VERSION`, starting at `0.1.0`) with multi-arch (`linux/amd64`, `linux/arm64`) GitHub Actions GHCR publishing (`actions/checkout@v6` for SHA-256 Git repos, auto patch bump on `main` pushes/merges).
- **Containerization:** Multi-stage `Dockerfile` (`alpine:3.21`, non-root UID/GID `10001`) + `docker-compose.yml` (`hostname: finrelay`, `user: "${PUID:-10001}:${PGID:-10001}"`, `stop_grace_period: 20s`).

### Repository Structure Overview
- `main.go` — entrypoint, embedded `VERSION`, config, store init, dual servers, graceful shutdown
- `VERSION` — single-source-of-truth SemVer string
- `src/config/` — `FINRELAY_*` env parsing, validation, log redaction
- `src/crypto/` — master key handling, `v1:` AES-256-GCM, SHA-256 hashing, `argon2id`, token redaction
- `src/store/` — SQLite WAL store, migrations `001`–`007`, admin/servers/users/settings/sync/seerr repositories, direct-token backfill
- `src/jellyfin/` — per-user Jellyfin client (`UserData` watch-state scan/update), `ProviderIds` index, ISO-639-2/flag formatting, `MediaInfo` parser
- `src/nuvio/` — Nuvio Supabase Auth + RPC client (rotating refresh tokens, no `p_offset` on progress pull)
- `src/syncer/` — per-user Nuvio ↔ Jellyfin polled watch-state sync engine (baseline merge, echo suppression, active-playback deferral, single-flight token refresh)
- `src/seerr/` — Seerr client (`X-Api-Key` + per-user `X-Api-User`), TMDb/Cinemeta verified resolver, pure-Go faststart MP4 status clips, cooldown/rate-limited request service
- `src/resolver/` — `jf:` / `tt` / `tmdb:` / `tvdb:` parser, TTL cache, per-user `ProviderIds` index cache
- `src/stremio/` — Stremio & `watch_state` v2 push/pull types, URL builders, handlers (incl. `ErrNotFound` Seerr hook)
- `src/proxy/` — zero-SSRF constant-memory stream/subtitle/image proxies
- `src/playback/` — Range-coalesced session tracker + `watch_state` v2 deduplication/in-place upgrade
- `src/server/` — isolated Delivery (`:7000`) & Admin (`:7001`) servers, REST API, UI handlers, rate limiter
- `src/web/` — embedded HTML templates, `app.js`, `style.css`, `logo.png`

---

## 4. Configuration & Operational Conventions

- **12-Factor Environment Variables (`FINRELAY_` prefix):**
  - `FINRELAY_DELIVERY_PORT` (default `7000`)
  - `FINRELAY_ADMIN_PORT` (default `7001`)
  - `FINRELAY_DATA_DIR` (default `/data`)
  - `FINRELAY_SECRET_KEY` (optional; auto-generated at `${FINRELAY_DATA_DIR}/master.key` if omitted)
  - `FINRELAY_LOG_LEVEL` (`debug`, `info`, `warn`, `error`; default `info`)
  - `FINRELAY_ADMIN_USER` / `FINRELAY_ADMIN_PASSWORD` (optional bootstrap credentials for headless first-run setup; password ≥ 8 chars)
  - `FINRELAY_TRUSTED_PROXIES` (optional comma-separated reverse proxy IPs/CIDRs allowed to supply `X-Forwarded-*` headers; empty by default)
- **Dynamic Runtime Config in SQLite:** Jellyfin servers (Server Name + HTTP/HTTPS Server URL), users, encrypted Jellyfin tokens, dual manifest tokens (**Manifest Proxied** + **Manifest Direct**, with persistent disable support), catalog/search/subtitles/images toggles, stream name prefix, global **Delivery URL**, **Catalog Sort** (`Recently Added` / `Title A–Z` / `Release Date`), heartbeat interval, stop grace period, and live log level live in SQLite and update without restarts.
- **Structured Logging:** JSON logs via `log/slog` to `stdout`, with `request_id` and redacted tokens/paths.
- **Graceful Shutdown:** Handles `SIGINT`/`SIGTERM` — drains Delivery first, flushes active playback `Stopped` reports to Jellyfin within 15s, drains Admin, and closes SQLite cleanly.

---

## 5. Quality & Testing Standards

- **Unit & Integration Tests:** All 12 test packages (`config`, `crypto`, `jellyfin`, `nuvio`, `playback`, `proxy`, `resolver`, `seerr`, `server`, `store`, `stremio`, `syncer`) use co-located `*_test.go` files and in-process mock `httptest` servers (zero external dependencies required).
- **Isolation & Security Tests:** Explicitly cover multi-user isolation, dual-token isolation (`?mode=direct` ignored on Proxied token; `/proxy/*` returns `404` on Direct token), startup backfill & v2→v3 DB migration, `EnableImages=false` gating, Range/`HEAD`/disconnect cancellation, `Content-Disposition` stripping, `watch_state` v2 dedupe & two-id-space resolution, CSRF/rate-limit enforcement, and strict dual-port isolation.

---

## 6. Licensing & Attribution

- Licensed under **GNU General Public License v3.0** ([LICENSE](./LICENSE)).
- Inspired in part by community Jellyfin-to-Stremio bridges (including `stremio-jellyfin-bridge`), redesigned from scratch for multi-user per-account authentication, dual-token proxied/direct delivery, AIOStreams compatibility, and an isolated management dashboard.
