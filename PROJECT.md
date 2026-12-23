# PROJECT.md — FinRelay Project Guidelines

This document defines the architectural vision, core domain rules, security invariants, and engineering guidelines for **FinRelay**.

---

## 1. Mission & Scope

**FinRelay** is a self-hosted, multi-user bridge that exposes Jellyfin libraries as **Stremio addons**, designed first and foremost to run on the same Docker network as **AIOStreams** (and also work with direct Stremio clients).

### Core Goals
1. **Per-User Identity & Playback Attribution**
   - Every Stremio addon manifest belongs to a specific FinRelay user mapped to a specific Jellyfin user account.
   - Authentication to Jellyfin is strictly **per user** (via Jellyfin user authentication tokens — never a shared/admin Jellyfin API key).
   - Library visibility, parental controls, watched status, and playback sessions belong to each respective Jellyfin user.
2. **Two Delivery Modes (Configurable Per User)**
   - **Proxied Mode:**
     `AIOStreams / Client -> FinRelay (results, metadata, images, subtitles, video stream) -> Jellyfin`
     All traffic — catalog, metadata, artwork, subtitles, and media bytes — flows through FinRelay. Jellyfin credentials never leave FinRelay, and FinRelay actively reports playback sessions back to Jellyfin.
   - **Direct (Non-Proxied) Mode:**
     `AIOStreams / Client -> FinRelay (catalog, metadata, stream & subtitle listings) -> Jellyfin`
     `AIOStreams / Client -> Jellyfin (video stream, subtitles, images)`
     FinRelay handles discovery and ID resolution, while media and subtitle bytes are served directly from Jellyfin using that user's per-user token and device identity.
3. **AIOStreams-First Networking & Marketplace Readiness**
   - Designed to sit on a shared Docker bridge network alongside AIOStreams (plain internal HTTP, no fragile local-IP wildcard HTTPS hacks).
   - Supports separate **internal** and **public/external** base URLs so FinRelay works whether AIOStreams proxies streams internally or hands URLs directly to remote Stremio clients.
   - Emits rich, deterministic stream metadata (resolution, video/audio codecs, HDR/DV, bitrate, audio/subtitle languages, file size, filename) using a stable `StreamParser`-friendly layout so AIOStreams filtering/sorting works immediately via Custom Addons and cleanly supports a future official **AIOStreams Marketplace Preset** (`finrelay.ts`).
4. **Dual-Port Isolation (Delivery vs. Admin)**
   - **Delivery Port (default `7000`):** Serves only Stremio addon protocol endpoints, proxy endpoints, and `/health`. Safe to expose to AIOStreams or a reverse proxy.
   - **Dashboard / Admin Port (default `7001`):** Serves the Web UI and Admin API for managing Jellyfin servers, users, credentials, and manifest mappings. Kept isolated from the delivery network/exposure surface.
5. **Future-Ready for Transcoding**
   - Initial releases focus on Direct Play / Direct Stream (no transcoding required).
   - Architecture preserves clean seams for future **Jellyfin-delegated HLS transcoding** (playlist rewriting + active encoding cleanup) and optional **local remuxing/transcoding**.

### Explicit Non-Goals (v1)
- Replacing Jellyfin's web client or media manager.
- Using a single global Jellyfin admin API key.
- Automatic LAN HTTPS certificate hacks (`local-ip.medicmobile.org` / `network_mode: host`); TLS termination belongs to a standard reverse proxy (Caddy, Traefik, Nginx) when external HTTPS is needed.
- On-the-fly video transcoding in v1 (planned for a later phase).

---

## 2. Domain Architecture & Key Invariants

### 2.1 Stremio Protocol Implementation
- Implement the Stremio Addon HTTP specification directly on the HTTP router — **do not** depend on `stremio-addon-sdk` or monkey-patches.
- All Stremio delivery endpoints are scoped by a per-user opaque manifest token:
  - `GET /{token}/manifest.json`
  - `GET /{token}/catalog/{type}/{id}.json` and `GET /{token}/catalog/{type}/{id}/{extra}.json`
  - `GET /{token}/meta/{type}/{id}.json`
  - `GET /{token}/stream/{type}/{id}.json`
  - `GET /{token}/subtitles/{type}/{id}.json`
- All Stremio endpoints must return proper CORS headers (`Access-Control-Allow-Origin: *`, `GET, HEAD, OPTIONS`).
- Supported ID prefixes:
  - `jf:` — native Jellyfin item IDs (from FinRelay catalogs)
  - `tt` — IMDb IDs (`tt1234567`, `tt1234567:season:episode`)
  - `tmdb:` — TMDb IDs (`tmdb:12345`, `tmdb:12345:season:episode`)
  - `tvdb:` — TVDb IDs (`tvdb:12345:season:episode`)

### 2.2 Jellyfin Per-User Authentication
- Authenticate each user against Jellyfin via `POST /Users/AuthenticateByName`.
- Assign each FinRelay user mapping a **stable, unique `DeviceId`** (e.g., `finrelay-<user-uuid>`) and send a proper `Authorization: MediaBrowser Client="FinRelay", Device="...", DeviceId="...", Version="...", Token="..."` header on every upstream Jellyfin request.
- Persist the Jellyfin `AccessToken` (and `UserId`) encrypted at rest. Do **not** store plaintext Jellyfin passwords. If a token is later revoked (HTTP `401`), mark the user's connection as needing re-authentication in the dashboard.

### 2.3 Playback Logging & Scrobbling Rules
- **Never** report `POST /Sessions/Playing` inside `/stream/{type}/{id}.json`. Stremio and AIOStreams query `/stream` merely to list available streams; reporting there causes false "Currently Watching" entries.
- In **Proxied Mode**:
  - Track active playback per `(user, itemId, mediaSourceId)` when actual media bytes are requested from the stream proxy endpoint.
  - Coalesce multiple concurrent HTTP `Range` requests from the same player/seek operation into a single logical Jellyfin playback session.
  - Report `POST /Sessions/Playing` on session start, periodic `POST /Sessions/Playing/Progress` heartbeats while active, and `POST /Sessions/Playing/Stopped` after an idle/disconnect grace period.
- In **Direct Mode**:
  - Direct URLs include the user's `AccessToken`, `DeviceId`, and `PlaySessionId` so Jellyfin attributes traffic to the right user/device. Full progress tick reporting requires Proxied Mode (or a future opt-in redirect/tracking mechanism).

### 2.4 Proxying Rules (Zero SSRF, Streaming First)
- **Never** implement an open proxy such as `/proxy?url=<arbitrary-url>`.
- Proxy routes must only accept typed Jellyfin identifiers validated against the user's configured Jellyfin server:
  - `GET|HEAD /{token}/proxy/stream/{itemId}/{mediaSourceId}`
  - `GET /{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{streamIndex}.{ext}`
  - `GET /{token}/proxy/image/{itemId}/{imageType}`
- Video proxy requirements:
  - Constant-memory streaming (never buffer media payloads in memory or on disk).
  - Full HTTP `Range` / `206 Partial Content` / `HEAD` passthrough.
  - Propagate client disconnect (`context.Context` cancellation) immediately to upstream Jellyfin requests.
- Image proxy requirements:
  - Strip `Content-Disposition: attachment` so Stremio clients render posters/backdrops inline.
  - Pass through `Content-Type`, `ETag`, and sensible `Cache-Control` headers.

### 2.5 Security & Privacy Invariants
- **Port Separation:** Admin API and Dashboard UI routes must **only** bind to the Admin listener; Stremio and proxy routes must **only** bind to the Delivery listener.
- **Encryption at Rest:** Encrypt stored Jellyfin `AccessToken`s in SQLite using authenticated encryption (AES-256-GCM) with a server master key (`FINRELAY_SECRET_KEY` env var or auto-generated key file with `0600` permissions in the data directory).
- **No Secret Leakage:**
  - Never log Jellyfin passwords, `AccessToken`s, `FINRELAY_SECRET_KEY`, admin session tokens, or full manifest tokens.
  - In Proxied Mode, never expose Jellyfin `api_key` or internal Jellyfin URLs in responses sent to clients.
- **Admin Auth:** The Admin Dashboard must be protected by authentication (bootstrapped via env or first-run setup) using salted password hashes (`argon2id` or `bcrypt`) and `HttpOnly`, `SameSite=Lax` session cookies.

---

## 3. Technology Direction

See [IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md) for the full language evaluation (Go vs. Node.js vs. Python).

**Recommended Stack:**
- **Backend:** Go (stdlib `net/http`, strong concurrency, zero-copy `Range` proxying, tiny static binary & Docker image, clean future HLS/FFmpeg process management).
- **Persistence:** SQLite (single-file database inside `/data`, versioned SQL migrations).
- **Admin Dashboard:** Lightweight embedded web UI served via `go:embed` (single binary, zero extra containers).
- **Containerization:** Multi-stage Docker build + `docker-compose.yml` with explicit support for joining an existing AIOStreams Docker network.

*(Stack choices may be finalized before Phase 1 implementation begins; update this section if the chosen language changes.)*

---

## 4. Configuration & Operational Conventions

- **12-Factor Environment Variables** with `FINRELAY_` prefix for server-level settings:
  - `FINRELAY_DELIVERY_PORT` (default `7000`)
  - `FINRELAY_ADMIN_PORT` (default `7001`)
  - `FINRELAY_DATA_DIR` (default `/data`)
  - `FINRELAY_SECRET_KEY` (optional; auto-generated & persisted in `FINRELAY_DATA_DIR` if omitted)
  - `FINRELAY_LOG_LEVEL` (`debug`, `info`, `warn`, `error`; default `info`)
  - `FINRELAY_ADMIN_USER` / `FINRELAY_ADMIN_PASSWORD` (optional bootstrap credentials for headless Docker deploys)
- **Dynamic Runtime Config in SQLite:** Jellyfin server URLs (internal & optional public), users, Jellyfin tokens, manifest tokens, delivery modes, library filters, and catalog toggles live in SQLite and are managed through the Admin Dashboard without container restarts.
- **Structured Logging:** JSON or clean structured key-value logs to `stdout`, with request IDs and user labels (never raw tokens).
- **Graceful Shutdown:** Handle `SIGINT`/`SIGTERM` cleanly — flush active playback `Stopped` reports to Jellyfin, drain HTTP servers with a timeout, and close SQLite cleanly.

---

## 5. Quality & Testing Standards

- **Unit & Integration Tests:** All Jellyfin client logic, Stremio protocol handlers, proxy Range/disconnect behavior, playback session coalescing, and encryption must be tested against an in-process mock Jellyfin HTTP server (no external Jellyfin server required to run tests).
- **User Isolation Tests:** Explicitly test that User A's manifest token can never read User B's Jellyfin token, items, or playback session, and invalid/revoked manifest tokens fail closed (`401`/`404`).
- **Port Isolation Tests:** Verify that admin endpoints are unreachable on the delivery server and vice versa.

---

## 6. Licensing & Attribution

- Licensed under **GNU General Public License v3.0** ([LICENSE](./LICENSE)).
- Inspired in part by community Jellyfin-to-Stremio bridges (including `stremio-jellyfin-bridge`), redesigned from scratch for multi-user per-account authentication, dual-mode proxied/direct delivery, AIOStreams compatibility, and an isolated management dashboard.
