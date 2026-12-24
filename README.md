# FinRelay

**FinRelay** is a self-hosted, multi-user bridge that turns your **Jellyfin** server into per-user **Stremio** addons — built to sit cleanly alongside **AIOStreams** on the same Docker network (or connect directly to Stremio).

Instead of sharing a single global Jellyfin API key across everyone, FinRelay authenticates **each user individually** with their own Jellyfin account and gives them their own Stremio manifest URL. That means everyone sees *their* libraries, respects *their* Jellyfin permissions, and logs watch history and playback activity to *their own* Jellyfin profile.

> **Project Status:** **v1 core (Phases 0–5)** is implemented — per-user Jellyfin auth, dynamic Stremio endpoints (`manifest`, `catalog`, `meta`, `stream`, `subtitles`), per-user `ProviderIds` indexing (for reliable IMDb/TMDb/TVDb resolution on stock Jellyfin), zero-SSRF video/subtitle/image proxies, Range-coalesced playback session tracking, the isolated Admin Dashboard (setup/login, CSRF, rate limiting, servers, users, token rotation, lookup tester, live sessions, global settings), and multi-arch Docker/GHCR setup are in place. Library visibility comes directly from each user's Jellyfin permissions, and the addon manifest name uses the Jellyfin server name. See [IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md) for the full design and Phase 6 roadmap.

---

## Why FinRelay?

Most existing Jellyfin-to-Stremio bridges are built for a single user using a shared admin API key and rely on LAN HTTPS workarounds. FinRelay is designed from scratch for multi-user self-hosted setups — especially setups powered by **AIOStreams**:

- **Per-User Jellyfin Authentication:** Each user authenticates with their own Jellyfin account (no shared admin API key, and FinRelay never stores plaintext Jellyfin passwords).
- **User-Level Manifests:** Every user gets a dedicated, rotatable Stremio manifest URL (`/{token}/manifest.json`) with independent settings, library access, and playback attribution.
- **Two Delivery Modes (Per User):**
  - **Proxied Mode:** All discovery, metadata, artwork, subtitles, and video streams flow through FinRelay. Jellyfin credentials stay completely private, and FinRelay reports live playback sessions (`Playing`, `Progress`, `Stopped`) to the right Jellyfin user.
  - **Direct (Non-Proxied) Mode:** FinRelay handles catalog, search, and stream/subtitle lookup, while AIOStreams or Stremio pulls video and subtitles straight from Jellyfin using that user's credentials.
- **AIOStreams-Friendly by Design:**
  - Built to run on the same Docker network as AIOStreams (simple internal HTTP — no hacky host-network SSL tricks).
  - Emits all available Jellyfin media versions (e.g., 4K + 1080p) with rich technical metadata (resolution, HDR/DV, codecs, audio channels, file size, filename) so AIOStreams filters, sorters, and formatters work out of the box.
  - Resolves `jf:`, IMDb (`tt`), TMDb (`tmdb:`), and TVDb (`tvdb:`) IDs.
- **Isolated Admin Dashboard (Separate Port):**
  - **Delivery Port (`7000`):** Exposes *only* Stremio addon and proxy endpoints.
  - **Dashboard Port (`7001`):** A dedicated web UI to configure your Jellyfin server(s), onboard users, toggle Proxied vs. Direct delivery, copy AIOStreams manifest URLs, rotate tokens, and inspect active sessions.
- **Future Transcoding Ready:** Starting with fast, zero-overhead Direct Play / Direct Stream, with clean architectural hooks planned for Jellyfin HLS transcoding (and optional local remuxing/transcoding) down the road.

---

## How Traffic Flows

### Proxied Mode
All results, metadata, artwork, subtitles, and video streams go through FinRelay:

```text
AIOStreams / Stremio ──(results, meta, images, subs, video)──► FinRelay (:7000) ──► Jellyfin
                                                                      │
                                             (per-user playback logs) └───────────► Jellyfin
```

### Direct (Non-Proxied) Mode
FinRelay handles discovery/results, while media and subtitles stream directly from Jellyfin:

```text
AIOStreams / Stremio ──(results, meta, stream/sub lists)──► FinRelay (:7000) ──► Jellyfin
AIOStreams / Stremio ──(video stream, subtitles, images)───────────────────────► Jellyfin
```

### Admin Dashboard (Isolated Port)
User configuration and credentials live on a separate port so the delivery surface stays minimal:

```text
Admin Browser ──► FinRelay Dashboard (:7001) ──► SQLite (encrypted tokens) & Jellyfin Auth
```

---

## Quick Start (Development)

Copy `.env.example` to `.env` (or pass environment variables directly), then run tests or start the base dual-port server:

```sh
# Run unit tests
go test ./...

# Start locally (stores SQLite DB & master key in ./data)
FINRELAY_DATA_DIR=./data go run .
```

Or build and run with [Dockerfile](./Dockerfile) and [docker-compose.yml](./docker-compose.yml) (exposes delivery on `:7000` and keeps the admin dashboard bound to `127.0.0.1:7001`):

```sh
docker compose up --build
```

Multi-arch container images (`linux/amd64`, `linux/arm64`) are configured to build and publish to GitHub Container Registry (`ghcr.io/pradumnk-mahanta/finrelay`) via [.github/workflows/docker-publish.yml](./.github/workflows/docker-publish.yml) on pushes to `main`, `v*.*.*` tags, or manual runs (PRs run tests and build checks without pushing).

Verify health on the delivery port:

```sh
curl http://localhost:7000/health
```

---

## Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `FINRELAY_DELIVERY_PORT` | `7000` | Port for Stremio addon and `/proxy/*` routes (must differ from Admin port). |
| `FINRELAY_ADMIN_PORT` | `7001` | Port for the isolated Admin Dashboard and `/api/*` routes. |
| `FINRELAY_DATA_DIR` | `/data` | Directory holding `finrelay.db` (SQLite WAL) and auto-generated `master.key`. |
| `FINRELAY_SECRET_KEY` | *(auto)* | Optional 32-byte hex or base64 master encryption key. If omitted, generated at `${FINRELAY_DATA_DIR}/master.key` (`0600`). |
| `FINRELAY_LOG_LEVEL` | `info` | Initial log level (`debug`, `info`, `warn`, `error`); overridable live in Global Settings. |
| `FINRELAY_ADMIN_USER` | *(unset)* | Optional first-run admin username (requires `FINRELAY_ADMIN_PASSWORD`). |
| `FINRELAY_ADMIN_PASSWORD` | *(unset)* | Optional first-run admin password (minimum 8 characters; ignored once an admin exists). |

---

## Deploying with AIOStreams (Docker Shared Network)

1. Attach `finrelay`, `jellyfin`, and `aiostreams` to the same Docker bridge network (see the commented `networks:` block in [docker-compose.yml](./docker-compose.yml)).
2. Keep the Admin Dashboard (`7001`) bound to `127.0.0.1`, LAN, or VPN — never expose it publicly alongside the delivery port.
3. Open `http://localhost:7001` and complete first-run setup (or set `FINRELAY_ADMIN_USER` / `FINRELAY_ADMIN_PASSWORD`).
4. Under **Servers**, add Jellyfin with **Server Name** and **Server URL** (HTTP or HTTPS, e.g., `http://jellyfin:8096` or `https://jf.example.com`). Click **Test Connection**.
5. Under **Users**, authenticate each user with their Jellyfin username/password (passwords are discarded immediately; only AES-256-GCM encrypted `AccessToken`s are stored).
6. Copy the user's **Manifest Proxied** (`http://<hostname>:7000/{proxiedToken}/manifest.json` by default — full playback logging and private credentials) or **Manifest Direct** (`http://<hostname>:7000/{directToken}/manifest.json` — direct Jellyfin links, e.g., for local LAN AIOStreams Variants) and add it under **Custom Addons** in AIOStreams. Use **Configure & Test → Lookup Tester** to inspect the exact Stremio stream/subtitle JSON.

### Reverse Proxy & Public URLs
- If Stremio clients reach FinRelay directly through Caddy, Traefik, or Nginx, forward `X-Forwarded-Proto` and `X-Forwarded-Host` (or explicitly set **Delivery URL** in **Settings**).
- **Images & SSL:** Serving images to HTTPS clients (such as AIOStreams or Stremio web) requires the image-serving URL — FinRelay's **Delivery URL** for **Manifest Proxied**, or your Jellyfin **Server URL** for **Manifest Direct** — to be behind an SSL certificate (HTTPS). If **Enable Images** is disabled, item detail views can use AIOStreams' metadata provider while catalog home-screen cards omit FinRelay posters.
- **Dual Manifests (AIOStreams Variants):** Every user automatically gets independent, rotatable **Manifest Proxied** and **Manifest Direct** tokens sharing one Jellyfin account. The Direct token cannot call `/proxy/*` routes, and the Proxied token cannot switch to Direct Mode.
- Ensure your reverse proxy routes only port `7000` publicly and leaves buffering disabled on `/proxy/stream/` paths so seeking and `Range` streaming stay instantaneous.

### Troubleshooting
- **Playback not showing in Jellyfin "Now Playing":** Use either **Proxied** mode (byte-stream tracking, activates after 256 KiB or 2s) or enable **Watch State** on the FinRelay addon inside AIOStreams (works in both **Direct** and **Proxied** modes via `watch_state` v2 push events when `WATCH_STATE_REPORT_ENABLED` is enabled in AIOStreams). Note that plain Stremio clients outside AIOStreams' reporting path only trigger tracking in **Proxied** mode.
- **`401` / "Re-auth Required" badge:** Jellyfin revoked that user's token or device. Open **Users → Configure & Test → Re-authenticate Jellyfin** to issue a fresh token.
- **Permission denied on `./data` bind mount:** The container defaults to non-root UID/GID `10001`. Either use a named Docker volume (`finrelay_data:/data`), set `PUID`/`PGID` for Compose's `user: "${PUID:-10001}:${PGID:-10001}"` (e.g., `1000:1000`), or run `chown -R 10001:10001 ./data`.
- **Docker shutdown stops before Jellyfin marks Stopped:** Keep `stop_grace_period: 20s` in Compose so FinRelay's 15s shutdown hook can flush active `Stopped` reports.

---

## Documentation

- **[IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md)** — Full technical blueprint, language comparison (Go vs. Node.js vs. Python), database schema, Stremio/proxy API specs, playback tracking design, and phased roadmap.
- **[PROJECT.md](./PROJECT.md)** — Core architecture principles, domain rules, and security invariants.
- **[AGENTS.md](./AGENTS.md)** — Guidelines and guardrails for AI coding agents contributing to this repository.

---

## Inspiration & Acknowledgments

FinRelay draws initial inspiration from community projects like `stremio-jellyfin-bridge` (particularly around Jellyfin image header quirks, strict IMDb/episode matching, and subtitle language handling), while being architected from the ground up for multi-user authentication, AIOStreams integration, SSRF-safe proxying, playback session tracking, and a dedicated management dashboard.

---

## AI Disclaimer

This project is designed, documented, and developed with the assistance of AI coding tools under human direction, architecture decisions, and review. While care is taken to follow security best practices and verify behavior through automated tests and real-world usage, please review configurations and updates carefully before exposing any self-hosted service outside your private network.

---

## License

FinRelay is licensed under the **GNU General Public License v3.0 (GPL-3.0)**. See [LICENSE](./LICENSE) for details.

