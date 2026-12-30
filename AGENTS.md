# AGENTS.md — Guidelines for AI Coding Agents

This file defines rules, workflows, and guardrails for AI agents working in the **FinRelay** repository.

---

## 1. Read First (Sources of Truth)

Before planning or making changes:
0. **Sync `init` with `main` first:** Always pull the latest `main` and rebase `init` onto it (`git pull --rebase origin main`) before starting any new change (see [Section 6](#6-documentation--git-hygiene)).
1. [PROJECT.md](./PROJECT.md) — Architecture, domain rules, and security invariants.
2. [IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md) — Current design, data model, API contracts, and phased roadmap.
3. [README.md](./README.md) — User-facing documentation and deployment overview.

Keep these documents synchronized whenever you change APIs, config variables, database schemas, or architecture.

---

## 2. Non-Negotiable Guardrails

Never violate these invariants:

1. **No Shared Jellyfin API Keys**
   - Every Jellyfin request on behalf of a user MUST use that user's own Jellyfin `AccessToken`, `UserId`, and unique `DeviceId`.
   - Never add a global `JELLYFIN_API_KEY` shortcut.
2. **Strict Dual-Port Isolation**
   - Delivery routes (`/{token}/manifest.json`, Stremio resources, `/proxy/...`, `/health`) belong **only** to the Delivery server.
   - Admin routes (dashboard UI, `/api/...`, user/server/credential management) belong **only** to the Admin server.
   - Never register admin middleware or handlers on the delivery mux, and never expose proxy streaming endpoints on the admin mux.
3. **Zero SSRF in Proxy Endpoints**
   - Never accept arbitrary URLs in query parameters or request bodies (e.g., no `/proxy-image?url=...`).
   - Always construct upstream Jellyfin URLs from the validated server base URL stored in the database plus sanitized path parameters (`itemId`, `mediaSourceId`, `streamIndex`, `imageType`).
4. **No Secret Leakage**
   - Never log Jellyfin passwords, Jellyfin `AccessToken`s, `FINRELAY_SECRET_KEY`, admin passwords/session cookies, or full manifest tokens. Redact or show at most a short non-sensitive prefix/ID in logs.
   - Never place Jellyfin credentials inside URLs returned in **Proxied Mode**.
   - Never store plaintext Jellyfin passwords in the database.
5. **No False Playback Logging**
   - Never call Jellyfin's `POST /Sessions/Playing` from `/stream` or `/meta` handlers.
   - Only report playback activity from actual media stream consumption (with proper Range-request coalescing and stop grace periods).
6. **Streaming & Resource Hygiene**
   - Never buffer video streams or large media responses in memory (`io.ReadAll` / full-body buffering is forbidden on media proxy paths).
   - Always propagate request context cancellation to upstream Jellyfin HTTP requests so client disconnects close upstream connections immediately.
   - Always support HTTP `Range` and `HEAD` on video proxy endpoints.
7. **No Patched Third-Party Stremio SDKs**
   - Implement the Stremio addon HTTP JSON endpoints directly. Keep dependencies minimal and auditable.

---

## 3. Working with Inspiration / Reference Code

- Reference projects (such as `stremio-jellyfin-bridge`) are **inspiration only** for understanding Stremio/Jellyfin quirks (e.g., stripping `Content-Disposition: attachment` on Jellyfin images, strict IMDb + Season/Episode verification, ISO-639-2 subtitle language mapping).
- Do **not** copy anti-patterns from reference code:
  - Single-user global API key
  - `stremio-addon-sdk` + `patch-package`
  - Arbitrary `?url=` image proxy
  - `network_mode: host` + `local-ip.medicmobile.org` HTTPS hacks
  - Hardcoding `MediaSources[0]` (always expose all media sources)

---

## 4. Coding & Architecture Standards

- **Keep changes surgical and cohesive:** Follow the existing package/module boundaries (`jellyfin`, `stremio`, `proxy`, `playback`, `store`, `admin`, `crypto`, `config`).
- **Fail closed:** Unknown manifest tokens, disabled users, or missing/expired Jellyfin credentials should return clean HTTP errors (`401`/`404`) or empty Stremio results where appropriate — never fall back to another user's credentials.
- **Separate Internal vs. Public URLs cleanly:** Always consider both Docker-internal consumers (AIOStreams on the same Docker network) and external Stremio clients when constructing returned URLs.
- **Explicit error handling:** Wrap errors with context; never silently swallow errors on auth, crypto, or database writes.
- **Comments:** Only comment non-obvious protocol quirks, concurrency invariants, or Jellyfin/Stremio edge cases — do not narrate obvious code.

---

## 5. Testing & Verification Requirements

Before marking any implementation task complete:
1. **Run the test suite** covering the modified packages (and full suite for cross-cutting changes).
2. **Test without external dependencies:** Use in-process mock Jellyfin servers (`httptest` or equivalent) for unit/integration tests.
3. **Cover edge cases explicitly:**
   - Multi-user isolation (two users with different tokens/libraries/modes)
   - ID resolution for `jf:`, `tt` (movie & `tt:S:E`), `tmdb:`, and `tvdb:`
   - HTTP `Range` requests, `HEAD` requests, upstream 404/500, and mid-stream client cancellation
   - Image proxy `Content-Disposition` stripping
   - Playback session start/progress/stop coalescing across multiple `Range` requests
   - Token rotation & revocation invalidating old manifest URLs immediately
4. **Build check:** Verify the project compiles cleanly (and Docker image builds cleanly when Dockerfiles or build pipelines change).

---

## 6. Documentation & Git Hygiene

- **Always sync `init` from `main` before new changes:** Before starting any new change on `init`, pull the latest `main` and rebase `init` onto it (`git pull --rebase origin main`). Resolve any conflicts carefully before editing; if `init` already has pushed commits that were rewritten by the rebase, confirm with the user before force-pushing (`--force-with-lease`).
- **Always open a PR after pushing to `init`:** Whenever committing and pushing changes to `init`, always create a pull request targeting `main` (if one isn't already open) and share the PR link with the user.
- Keep `README.md` human-friendly, accurate, and up to date with any new environment variables, ports, or setup steps.
- Maintain the AI disclosure in `README.md`.
- Never commit `.env` files, SQLite `.db` files, master keys, or real Jellyfin tokens/URLs.
- Keep commits focused and well-scoped; follow repository commit conventions.
