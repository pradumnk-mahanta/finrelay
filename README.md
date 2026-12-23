# Finrelay

**Finrelay** is a self-hosted, multi-user bridge that turns your **Jellyfin** server into per-user **Stremio** addons — built to sit cleanly alongside **AIOStreams** on the same Docker network (or connect directly to Stremio).

Instead of sharing a single global Jellyfin API key across everyone, Finrelay authenticates **each user individually** with their own Jellyfin account and gives them their own Stremio manifest URL. That means everyone sees *their* libraries, respects *their* Jellyfin permissions, and logs watch history and playback activity to *their own* Jellyfin profile.

> **Project Status:** **Phase 0 (Base Project)** is scaffolded and runnable — Go module, config loader, AES-256-GCM / `argon2id` crypto, SQLite schema migrations, isolated dual-port HTTP skeleton, and Docker setup are in place. Jellyfin integration, Stremio routes, proxying, playback tracking, and the full Admin Dashboard UI come next in Phases 1–4. See [IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md) for the full design and phased roadmap.

---

## Why Finrelay?

Most existing Jellyfin-to-Stremio bridges are built for a single user using a shared admin API key and rely on LAN HTTPS workarounds. Finrelay is designed from scratch for multi-user self-hosted setups — especially setups powered by **AIOStreams**:

- **Per-User Jellyfin Authentication:** Each user authenticates with their own Jellyfin account (no shared admin API key, and Finrelay never stores plaintext Jellyfin passwords).
- **User-Level Manifests:** Every user gets a dedicated, rotatable Stremio manifest URL (`/{token}/manifest.json`) with independent settings, library access, and playback attribution.
- **Two Delivery Modes (Per User):**
  - **Proxied Mode:** All discovery, metadata, artwork, subtitles, and video streams flow through Finrelay. Jellyfin credentials stay completely private, and Finrelay reports live playback sessions (`Playing`, `Progress`, `Stopped`) to the right Jellyfin user.
  - **Direct (Non-Proxied) Mode:** Finrelay handles catalog, search, and stream/subtitle lookup, while AIOStreams or Stremio pulls video and subtitles straight from Jellyfin using that user's credentials.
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
All results, metadata, artwork, subtitles, and video streams go through Finrelay:

```text
AIOStreams / Stremio ──(results, meta, images, subs, video)──► Finrelay (:7000) ──► Jellyfin
                                                                      │
                                             (per-user playback logs) └───────────► Jellyfin
```

### Direct (Non-Proxied) Mode
Finrelay handles discovery/results, while media and subtitles stream directly from Jellyfin:

```text
AIOStreams / Stremio ──(results, meta, stream/sub lists)──► Finrelay (:7000) ──► Jellyfin
AIOStreams / Stremio ──(video stream, subtitles, images)───────────────────────► Jellyfin
```

### Admin Dashboard (Isolated Port)
User configuration and credentials live on a separate port so the delivery surface stays minimal:

```text
Admin Browser ──► Finrelay Dashboard (:7001) ──► SQLite (encrypted tokens) & Jellyfin Auth
```

---

## Quick Start (Development)

Copy `.env.example` to `.env` (or pass environment variables directly), then run tests or start the base dual-port server:

```sh
# Run unit tests
go test ./...

# Start locally (stores SQLite DB & master key in ./data)
FINRELAY_DATA_DIR=./data go run ./cmd/finrelay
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

## Documentation

- **[IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md)** — Full technical blueprint, language comparison (Go vs. Node.js vs. Python), database schema, Stremio/proxy API specs, playback tracking design, and phased roadmap.
- **[PROJECT.md](./PROJECT.md)** — Core architecture principles, domain rules, and security invariants.
- **[AGENTS.md](./AGENTS.md)** — Guidelines and guardrails for AI coding agents contributing to this repository.

---

## Inspiration & Acknowledgments

Finrelay draws initial inspiration from community projects like `stremio-jellyfin-bridge` (particularly around Jellyfin image header quirks, strict IMDb/episode matching, and subtitle language handling), while being architected from the ground up for multi-user authentication, AIOStreams integration, SSRF-safe proxying, playback session tracking, and a dedicated management dashboard.

---

## AI Disclaimer

This project is designed, documented, and developed with the assistance of AI coding tools under human direction, architecture decisions, and review. While care is taken to follow security best practices and verify behavior through automated tests and real-world usage, please review configurations and updates carefully before exposing any self-hosted service outside your private network.

---

## License

Finrelay is licensed under the **GNU General Public License v3.0 (GPL-3.0)**. See [LICENSE](./LICENSE) for details.

