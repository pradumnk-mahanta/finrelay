# FinRelay

**FinRelay** is a self-hosted, multi-user bridge that turns your **Jellyfin** server into per-user **Stremio** addons — built to sit cleanly alongside **AIOStreams** on the same Docker network (or connect directly to Stremio).

Instead of sharing a single global Jellyfin API key across everyone, FinRelay authenticates **each user individually** with their own Jellyfin account and automatically issues **two independent manifest URLs per user**: **Manifest Proxied** and **Manifest Direct**. Everyone sees *their* libraries, respects *their* Jellyfin permissions, and logs watch history and playback activity to *their own* Jellyfin profile.

> **Project Status (`v0.1.0`):** **Phases 0–5, Phase 6 (Watch-State Sync Ecosystem), and Phase 10 (Seerr Media Request Integration) are implemented and tested** — per-user Jellyfin auth, dual manifest tokens (`Manifest Proxied` + `Manifest Direct`), dynamic per-library Stremio endpoints (`manifest`, `catalog`, `meta`, `stream`, `subtitles`), embedded 256×256 logo (`GET /logo.png` + HTTPS fallback), per-user `ProviderIds` indexing (reliable IMDb/TMDb/TVDb lookup on stock Jellyfin), zero-SSRF video/subtitle/image proxies, per-user **Enable Metadata**, **Enable Subtitles**, **Enable Search**, and **Enable Catalogs** toggles, Range-coalesced playback tracking + AIOStreams `watch_state` v2 push & pull, built-in polled Nuvio ↔ Jellyfin watch-state sync (defaulting to `nuvio_to_jellyfin`), Seerr missing-media request integration (`mp4_action` & `external_url` confirm page, per-user `X-Api-User`), isolated Admin Dashboard, and multi-arch Docker/GHCR CI with automatic `VERSION` bumping. See [IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md) for the full as-built architecture and remaining roadmap (Phases 7–9).

---

## Why FinRelay?

- **Per-User Jellyfin Authentication:** Each user authenticates with their own Jellyfin account (no shared admin API key, and FinRelay never stores plaintext Jellyfin passwords).
- **Dual Manifests Per User (Zero Account Duplication):**
  - **Manifest Proxied** (`/{proxiedToken}/manifest.json`): All discovery, metadata, artwork, subtitles, and video streams flow through FinRelay. Jellyfin credentials stay hidden, and FinRelay reports live playback sessions (`Playing`, `Progress`, `Stopped`) to Jellyfin for any client (including Stremio and Nuvio).
  - **Manifest Direct** (`/{directToken}/manifest.json`): FinRelay handles discovery, search, and listings, while clients stream directly from Jellyfin using that user's credentials. Exposed as `FinRelay · <ServerName> (Direct)` and blocked (`404`) from `/proxy/*` so both can be paired cleanly with **AIOStreams Variants** (e.g., Proxied outside, Direct on home LAN).
- **AIOStreams-First Design:**
  - Runs on a shared Docker bridge network next to AIOStreams (no fragile host-network SSL hacks).
  - Uses each Jellyfin server's real library views as separate catalogs and displays `FinRelay · <ServerName>` as the addon name.
  - Emits **all** Jellyfin media versions (e.g., 4K + 1080p) with probed resolution, bit depth, HDR/DV, video/audio codecs, channels, duration, file size, filename, `folderName` tags, and audio-only flag labels for AIOStreams' `StreamParser` / formatters.
  - Resolves `jf:`, IMDb (`tt`), TMDb (`tmdb:`), and TVDb (`tvdb:`) IDs reliably via a cached per-user `ProviderIds` index.
  - Supports **AIOStreams Watch State v2 push & pull** (`start`, `pause`, `stop`, `played`, `unplayed` push + `GET /{token}/watch_state/pull.json` Continue Watching / watched pull) for Jellyfin-client playback in AIOStreams.
- **Nuvio ↔ Jellyfin Watch-State Sync (Built-in, Opt-In):**
  - Per-user polled sync of IMDb-matched watched movies/episodes and resume positions against Nuvio profiles (`1–6`), defaulting to `nuvio_to_jellyfin` (also supports `bidirectional` with echo suppression and `jellyfin_to_nuvio`), with single-flight rotating refresh token persistence, active-playback deferral, and optional self-hosted Supabase overrides under **Users → Configure & Test**.
- **Seerr Media Request Integration (Opt-In):**
  - Pairs Seerr (Overseerr/Jellyseerr) with each Jellyfin server using an encrypted `X-Api-Key` and attributes every request strictly to the mapped FinRelay user (`X-Api-User`), using Seerr's default Radarr/Sonarr settings.
  - Emits clickable request entries only when a movie or episode is missing from Jellyfin (default `mp4_action` inline status clip, or `external_url` CSRF-protected confirmation page; `HEAD`/browsing never submits requests). Supports optional TMDb API key or verified Cinemeta + Seerr IMDb fallback.
- **Isolated Admin Dashboard (Separate Port):**
  - **Delivery Port (`7000`):** Serves *only* Stremio/watch_state/proxy endpoints, `/health`, and `/logo.png`.
  - **Admin Port (`7001`):** Manages Jellyfin servers, users, dual manifest tokens, Lookup Tester, live active sessions, and global settings.
- **Future Transcoding Ready:** Clean architectural boundaries for Jellyfin-delegated HLS transcoding or local FFmpeg workers in Phase 8.

---

## How Traffic Flows

### Manifest Proxied (default for remote clients / playback tracking)
```text
AIOStreams / Client ──(results, meta, images, subs, video)──► FinRelay (:7000) ──► Jellyfin
                                                                    │
                                          (per-user playback logs)  └────────────► Jellyfin
```

### Manifest Direct (optional for local LAN / AIOStreams Variants)
```text
AIOStreams / Client ──(results, meta, stream/sub lists, watch_state)──► FinRelay (:7000) ──► Jellyfin
AIOStreams / Client ──(video stream, subtitles, images)────────────────────────────────────► Jellyfin
```

### Admin Dashboard (Isolated Port)
```text
Admin Browser ──► FinRelay Dashboard (:7001) ──► SQLite (AES-256-GCM tokens) & Jellyfin Auth
```

---

## Project Structure

```text
finrelay/
├── main.go                               # Entrypoint (//go:embed VERSION, dual servers, graceful shutdown)
├── VERSION                               # SemVer source of truth (0.1.0; auto-bumped on main merges)
├── Dockerfile                            # Multi-stage static Go build (alpine:3.21, non-root UID 10001)
├── docker-compose.yml                    # Example Compose (hostname: finrelay, PUID:PGID, stop_grace_period: 20s)
├── .github/workflows/docker-publish.yml  # Vet/test, VERSION bump, multi-arch GHCR publish
├── src/
│   ├── config/                           # FINRELAY_* env parsing & validation
│   ├── crypto/                           # Master key, v1: AES-256-GCM, SHA-256, argon2id
│   ├── store/                            # SQLite WAL, embedded migrations 001–006, CRUD, sync & Seerr repos
│   ├── jellyfin/                         # Per-user Jellyfin client, UserData sync, ProviderIds index, media/lang parsers
│   ├── nuvio/                            # Nuvio Supabase Auth + RPC client (rotating refresh tokens)
│   ├── syncer/                           # Per-user polled Nuvio <-> Jellyfin watch-state sync engine
│   ├── seerr/                            # Seerr API client, TMDb/Cinemeta resolver, MP4 status clips & request service
│   ├── resolver/                         # jf:/tt/tmdb:/tvdb: parser + TTL & ProviderIds index caches
│   ├── stremio/                          # Stremio & watch_state v2 push/pull types, URL builders, handlers
│   ├── proxy/                            # Zero-SSRF 64 KiB streaming proxies (video Range, srt/vtt, images)
│   ├── playback/                         # Range-coalesced session tracker + watch_state v2 dedupe
│   ├── server/                           # Delivery (:7000) & Admin (:7001) routers, REST API, rate limiter
│   └── web/                              # Embedded html/template UI, app.js, style.css, 256×256 logo.png
├── PROJECT.md
├── AGENTS.md
├── IMPLEMENTATION_PLAN.md
└── README.md
```

---

## Quick Start (Development)

Requires **Go 1.26+**. Copy `.env.example` to `.env` (or pass environment variables directly), then run tests or start the dual-port server:

```sh
# Run the full unit & integration test suite
go test ./...

# Start locally (stores SQLite DB & master key in ./data)
FINRELAY_DATA_DIR=./data go run .
```

Or build and run with [Dockerfile](./Dockerfile) and [docker-compose.yml](./docker-compose.yml) (exposes delivery on `:7000`, binds admin to `127.0.0.1:7001`, sets `hostname: finrelay`, and supports `PUID`/`PGID` via `user: "${PUID:-10001}:${PGID:-10001}"`):

```sh
docker compose up --build
```

Multi-arch container images (`linux/amd64`, `linux/arm64`) are built and published to `ghcr.io/pradumnk-mahanta/finrelay` by [.github/workflows/docker-publish.yml](./.github/workflows/docker-publish.yml) on pushes/merges to `main` (auto-incrementing the patch version in `VERSION`).

Verify health on the delivery port:

```sh
curl http://localhost:7000/health
```

---

## Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `FINRELAY_DELIVERY_PORT` | `7000` | Port for Stremio, `watch_state`, `/proxy/*`, `/health`, and `/logo.png` (must differ from Admin port). |
| `FINRELAY_ADMIN_PORT` | `7001` | Port for the isolated Admin Dashboard and `/api/*` routes. |
| `FINRELAY_DATA_DIR` | `/data` | Directory holding `finrelay.db` (SQLite WAL) and auto-generated `master.key`. |
| `FINRELAY_SECRET_KEY` | *(auto)* | Optional 32-byte hex or base64 master encryption key. If omitted, generated at `${FINRELAY_DATA_DIR}/master.key` (`0600`). |
| `FINRELAY_LOG_LEVEL` | `info` | Initial log level (`debug`, `info`, `warn`, `error`); overridable live in Global Settings. |
| `FINRELAY_ADMIN_USER` | *(unset)* | Optional first-run admin username (requires `FINRELAY_ADMIN_PASSWORD`). |
| `FINRELAY_ADMIN_PASSWORD` | *(unset)* | Optional first-run admin password (minimum 8 characters; ignored once an admin exists). |
| `FINRELAY_TRUSTED_PROXIES` | *(empty)* | Optional comma-separated reverse proxy IPs/CIDRs allowed to supply `X-Forwarded-*` headers (for Delivery URL fallback, `Secure` cookies, and per-client auth rate limiting). Empty fails closed. |

---

## Deploying with AIOStreams (Docker Shared Network)

1. Attach `finrelay`, `jellyfin`, and `aiostreams` to the same Docker bridge network (see the commented `networks:` block in [docker-compose.yml](./docker-compose.yml)). Keep `hostname: finrelay` so default Manifest URLs use `http://finrelay:7000`.
2. Keep the Admin Dashboard (`7001`) bound to `127.0.0.1`, LAN, or VPN — never expose it publicly.
3. Open `http://localhost:7001` and complete first-run setup (or bootstrap with `FINRELAY_ADMIN_USER` / `FINRELAY_ADMIN_PASSWORD`).
4. Under **Servers**, add Jellyfin with **Server Name** and **Server URL** (HTTP or HTTPS, e.g., `http://jellyfin:8096` or `https://jf.example.com`). Click **Test Connection**.
5. Under **Users**, authenticate each user with their Jellyfin username/password (passwords are discarded immediately; only AES-256-GCM encrypted `AccessToken`s are stored).
6. Copy the user's **Manifest Proxied** (`http://<hostname>:7000/{proxiedToken}/manifest.json` — playback logging and private credentials) and/or **Manifest Direct** (`http://<hostname>:7000/{directToken}/manifest.json` — direct Jellyfin URLs for local LAN / AIOStreams Variants) and add them under **Custom Addons** in AIOStreams. Use **Configure & Test → Lookup Tester** to preview exact Stremio stream/subtitle JSON (always rendered in Proxied form so tokens stay hidden).

### AIOStreams Integration Notes
- **Reverse Proxy & SSL:** If clients connect directly to FinRelay through Caddy, Traefik, or NPMplus, route only port `7000`, disable proxy buffering on `/proxy/stream/`, forward `X-Forwarded-Proto`/`X-Forwarded-Host` (or set **Delivery URL** in **Settings**).
- **Images & SSL:** Serving images to HTTPS clients (AIOStreams / Stremio web) requires HTTPS on the image-serving URL — FinRelay's **Delivery URL** for **Manifest Proxied**, or Jellyfin's **Server URL** for **Manifest Direct** — **or** setting `JELLYFIN_IMAGE_DELIVERY=relay` in AIOStreams so AIOStreams pipes images over its own HTTPS origin. Disabling **Enable Images** omits artwork from catalog/meta responses and returns `404` on `/proxy/image/*` (detail pages can still fall back to AIOStreams' metadata provider, though catalog home-screen cards omit FinRelay posters).
- **Dual Manifests & AIOStreams Variants:** Because every user has independent **Manifest Proxied** and **Manifest Direct** tokens sharing one Jellyfin account, you can keep **Manifest Proxied** in AIOStreams' Built-in Proxy (`ALLOW_PRIVATE_URLS=true`) for remote devices and switch to **Manifest Direct** (unchecked in `Proxied Addons`) via a conditional `LAN` Variant using `includes(header('x-forwarded-for'), ...)` with `enable`/`disable presets[...]` when using split-horizon DNS at home. Remember that Direct mode requires `Server URL` to be HTTPS for browser clients.
- **Database Upgrades & Backups:** Pending SQLite migrations (`001`–`007`) and Direct token backfills run automatically on boot. When moving `/data` to another host, stop FinRelay first so WAL flushes cleanly and keep the exact same `FINRELAY_SECRET_KEY` (or `master.key`).
- **Nuvio Watch-State Sync Limitations:** Nuvio's Supabase RPC API is unofficial and polled (not live "Now Playing"); only IMDb-matched movies/episodes are synced in v1, and unknown-title progress pushes (`Jellyfin -> Nuvio`) are skipped and counted rather than modifying the user's Nuvio library.
- **Seerr Action Clips, Separate Manifest & AIOStreams Filters:** Default `mp4_action` clips are generated purely in Go (`src/seerr/clips.go`, H.264 Baseline `I_PCM`, faststart) with zero external dependencies; optional `scripts/generate_seerr_clips.sh` can produce `ffmpeg`-encoded clips with audio. Each user can optionally enable **Separate Seerr Manifest** (**Users → Configure & Test → Seerr Media Requests**) to isolate Seerr requests into a dedicated stream-only **Manifest Seerr** URL (removing Seerr entries from that user's FinRelay manifests). If you enforce strict `requiredResolutions` filters in AIOStreams, add a Stream Expression exception for Seerr request entries. On **Manifest Direct** setups without AIOStreams' proxy, HTTPS clients need an HTTPS **Delivery URL** to reach FinRelay's `/seerr/*` action endpoints.

### Troubleshooting
- **Playback not showing in Jellyfin "Now Playing":** Use **Manifest Proxied** (byte-stream tracking activates after `256 KiB` or `2s`) or connect a Jellyfin-compatible client to AIOStreams with `WATCH_STATE_REPORT_ENABLED=true` (`watch_state` v2 push works for both Direct and Proxied). Plain Stremio/Nuvio clients via `manifest.json` only trigger tracking on **Manifest Proxied**.
- **`401` / "Re-auth Required" badge:** Jellyfin revoked that user's token or device. Open **Users → Configure & Test → Re-authenticate Jellyfin** to issue a fresh token.
- **Permission denied on `./data` bind mount:** The container defaults to UID/GID `10001`. Either use a named Docker volume (`finrelay_data:/data`), or set `PUID`/`PGID` in Compose (`user: "${PUID:-10001}:${PGID:-10001}"`, e.g., `1000:1000`) **with a host bind mount** (`./data:/data`), or run `chown -R 10001:10001 ./data`. (Do not override `PUID`/`PGID` with a fresh named volume.)
- **Docker shutdown stops before Jellyfin marks Stopped:** Keep `stop_grace_period: 20s` in Compose so FinRelay's 15s shutdown hook can flush active `Stopped` reports.

---

## Documentation

- **[IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md)** — As-built architecture, database schema, API contracts, Phases 0–6 & 10 completion record, remaining roadmap (Phases 7–9), and detailed variations log.
- **[PROJECT.md](./PROJECT.md)** — Core architecture principles, domain rules, and security invariants.
- **[AGENTS.md](./AGENTS.md)** — Guidelines and guardrails for AI coding agents contributing to this repository.

---

## Inspiration & Acknowledgments

FinRelay draws initial inspiration from community projects like `stremio-jellyfin-bridge` (particularly around Jellyfin image header quirks, strict IMDb/episode matching, and subtitle language handling), while being architected from the ground up for multi-user authentication, dual-manifest delivery, AIOStreams integration, SSRF-safe proxying, playback session tracking, and a dedicated management dashboard.

---

## AI Disclaimer

This project is designed, documented, and developed with the assistance of AI coding tools under human direction, architecture decisions, and review. While care is taken to follow security best practices and verify behavior through automated tests and real-world usage, please review configurations and updates carefully before exposing any self-hosted service outside your private network.

---

## License

FinRelay is licensed under the **GNU General Public License v3.0 (GPL-3.0)**. See [LICENSE](./LICENSE) for details.
