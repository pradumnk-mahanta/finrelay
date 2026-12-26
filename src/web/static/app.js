(() => {
  const csrfMeta = document.querySelector('meta[name="csrf-token"]');
  const csrfToken = csrfMeta ? csrfMeta.getAttribute("content") : "";

  const apiHeaders = () => ({
    "Content-Type": "application/json",
    "X-CSRF-Token": csrfToken,
  });

  // Confirmation dialogs on destructive forms.
  document.addEventListener("submit", (event) => {
    const form = event.target.closest("form[data-confirm]");
    if (form && !window.confirm(form.getAttribute("data-confirm"))) {
      event.preventDefault();
    }
  });

  // One-click clipboard copy buttons for manifest URLs.
  document.addEventListener("click", async (event) => {
    const copyBtn = event.target.closest("[data-copy-target]");
    if (copyBtn) {
      const input = document.querySelector(copyBtn.getAttribute("data-copy-target"));
      if (!input) return;
      try {
        await navigator.clipboard.writeText(input.value);
      } catch {
        input.select();
        document.execCommand("copy");
      }
      const prev = copyBtn.textContent;
      copyBtn.textContent = "Copied";
      setTimeout(() => { copyBtn.textContent = prev; }, 1200);
      return;
    }

    // Test unsaved Jellyfin server URL.
    const testUrlBtn = event.target.closest("[data-test-url]");
    if (testUrlBtn) {
      const urlInput = document.querySelector(testUrlBtn.getAttribute("data-test-url"));
      const out = document.querySelector(testUrlBtn.getAttribute("data-test-out"));
      if (!urlInput || !out) return;
      out.textContent = "Testing...";
      try {
        const res = await fetch("/api/servers/test", {
          method: "POST",
          headers: apiHeaders(),
          body: JSON.stringify({ url: urlInput.value }),
        });
        const data = await res.json();
        out.textContent = data.ok
          ? `Connected: ${data.server_name} (v${data.version})`
          : `Failed: ${data.error || "unreachable"}`;
      } catch {
        out.textContent = "Failed: request error";
      }
      return;
    }

    // Test saved Jellyfin server.
    const testSrvBtn = event.target.closest("[data-test-server]");
    if (testSrvBtn) {
      const id = testSrvBtn.getAttribute("data-test-server");
      const out = document.querySelector(testSrvBtn.getAttribute("data-test-out"));
      if (!out) return;
      out.textContent = "Testing...";
      try {
        const res = await fetch(`/api/servers/${encodeURIComponent(id)}/test`, {
          method: "POST",
          headers: apiHeaders(),
        });
        const data = await res.json();
        out.textContent = data.ok
          ? `Connected: ${data.server_name} (v${data.version})`
          : `Failed: ${data.error || "unreachable"}`;
      } catch {
        out.textContent = "Failed: request error";
      }
      return;
    }

    // Test Seerr server pairing (saved or unsaved URL/API key).
    const testSeerrBtn = event.target.closest("[data-test-seerr]");
    if (testSeerrBtn) {
      const id = testSeerrBtn.getAttribute("data-test-seerr");
      const urlInput = document.querySelector(testSeerrBtn.getAttribute("data-seerr-url"));
      const keyInput = document.querySelector(testSeerrBtn.getAttribute("data-seerr-key"));
      const out = document.querySelector(testSeerrBtn.getAttribute("data-test-out"));
      if (!out) return;
      out.textContent = "Testing...";
      try {
        const res = await fetch(`/api/servers/${encodeURIComponent(id)}/seerr/test`, {
          method: "POST",
          headers: apiHeaders(),
          body: JSON.stringify({
            url: urlInput ? urlInput.value : "",
            api_key: keyInput ? keyInput.value : "",
          }),
        });
        const data = await res.json();
        out.textContent = data.ok
          ? `Connected: Seerr v${data.version || "?"}`
          : `Failed: ${data.error || "unreachable"}`;
      } catch {
        out.textContent = "Failed: request error";
      }
      return;
    }

    // Auto-detect Seerr numeric user ID from the FinRelay user's Jellyfin account.
    const detectSeerrBtn = event.target.closest("[data-detect-seerr-user]");
    if (detectSeerrBtn) {
      const userId = detectSeerrBtn.getAttribute("data-detect-seerr-user");
      const target = document.querySelector(detectSeerrBtn.getAttribute("data-target"));
      const out = document.querySelector(detectSeerrBtn.getAttribute("data-test-out"));
      if (out) out.textContent = "Detecting...";
      try {
        const res = await fetch(`/api/users/${encodeURIComponent(userId)}/seerr/detect-user`, {
          method: "POST",
          headers: apiHeaders(),
        });
        const data = await res.json();
        if (data.ok && data.seerr_user_id) {
          if (target) target.value = String(data.seerr_user_id);
          if (out) out.textContent = `Found #${data.seerr_user_id}${data.display_name ? ` (${data.display_name})` : ""}`;
        } else if (out) {
          out.textContent = `Not found: ${data.error || "unknown error"}`;
        }
      } catch {
        if (out) out.textContent = "Detection request failed.";
      }
      return;
    }

    // Load Nuvio profiles (1-6) using ephemeral credentials without persisting password.
    const nuvioBtn = event.target.closest("[data-load-nuvio-profiles]");
    if (nuvioBtn) {
      const userId = nuvioBtn.getAttribute("data-load-nuvio-profiles");
      const emailEl = document.getElementById("nuvio-email");
      const passEl = document.getElementById("nuvio-password");
      const baseEl = document.getElementById("nuvio-api-base");
      const anonEl = document.getElementById("nuvio-anon-key");
      const selectEl = document.getElementById("nuvio-profile-index");
      const nameEl = document.getElementById("nuvio-profile-name");
      const out = document.getElementById("nuvio-profiles-out");
      if (!emailEl || !passEl || !selectEl) return;
      if (out) out.textContent = "Loading profiles...";
      try {
        const res = await fetch(`/api/users/${encodeURIComponent(userId)}/sync/nuvio/profiles`, {
          method: "POST",
          headers: apiHeaders(),
          body: JSON.stringify({
            email: emailEl.value,
            password: passEl.value,
            api_base_url: baseEl ? baseEl.value : "",
            anon_key: anonEl ? anonEl.value : "",
          }),
        });
        const data = await res.json();
        if (!res.ok || !Array.isArray(data.profiles)) {
          if (out) out.textContent = `Failed: ${data.error || "could not load profiles"}`;
          return;
        }
        const prev = selectEl.value;
        selectEl.replaceChildren();
        for (const p of data.profiles) {
          const opt = document.createElement("option");
          opt.value = String(p.profile_index);
          opt.textContent = `Profile ${p.profile_index}${p.name ? ` — ${p.name}` : ""}`;
          opt.dataset.profileName = p.name || "";
          if (String(p.profile_index) === prev) opt.selected = true;
          selectEl.appendChild(opt);
        }
        const selected = selectEl.options[selectEl.selectedIndex];
        if (selected && nameEl && selected.dataset.profileName) {
          nameEl.value = selected.dataset.profileName;
        }
        if (out) out.textContent = `Loaded ${data.profiles.length} profile(s).`;
      } catch {
        if (out) out.textContent = "Failed: request error";
      }
      return;
    }

    // Built-in Stremio stream/subtitle lookup tester.
    const lookupBtn = event.target.closest("[data-lookup-user]");
    if (lookupBtn) {
      const userId = lookupBtn.getAttribute("data-lookup-user");
      const idVal = (document.getElementById("lookup-id") || {}).value || "";
      const typeVal = (document.getElementById("lookup-type") || {}).value || "movie";
      const out = document.getElementById("lookup-output");
      if (!out) return;
      out.hidden = false;
      out.textContent = "Querying Jellyfin...";
      try {
        const res = await fetch(`/api/users/${encodeURIComponent(userId)}/lookup`, {
          method: "POST",
          headers: apiHeaders(),
          body: JSON.stringify({ id: idVal, type: typeVal }),
        });
        const data = await res.json();
        out.textContent = JSON.stringify(data, null, 2);
      } catch {
        out.textContent = "Lookup request failed.";
      }
    }
  });

  // Keep Nuvio profile name synced when switching the loaded profile dropdown.
  const nuvioProfileSelect = document.getElementById("nuvio-profile-index");
  if (nuvioProfileSelect) {
    nuvioProfileSelect.addEventListener("change", () => {
      const nameEl = document.getElementById("nuvio-profile-name");
      const selected = nuvioProfileSelect.options[nuvioProfileSelect.selectedIndex];
      if (nameEl && selected && selected.dataset.profileName !== undefined) {
        nameEl.value = selected.dataset.profileName;
      }
    });
  }

  // Auto-refresh active playback sessions table on Overview page.
  const pollContainer = document.querySelector("[data-sessions-poll]");
  if (pollContainer) {
    const interval = Number(pollContainer.getAttribute("data-sessions-poll")) || 5000;
    const tbody = document.getElementById("sessions-tbody");
    const countEl = document.getElementById("session-count");

    const cell = (text) => {
      const td = document.createElement("td");
      td.textContent = text;
      return td;
    };

    const refresh = async () => {
      try {
        const res = await fetch("/api/sessions", { headers: { Accept: "application/json" } });
        if (!res.ok || !tbody || !countEl) return;
        const data = await res.json();
        const sessions = Array.isArray(data.sessions) ? data.sessions : [];
        countEl.textContent = `${sessions.length} active`;
        tbody.replaceChildren();
        if (sessions.length === 0) {
          const tr = document.createElement("tr");
          const td = document.createElement("td");
          td.colSpan = 6;
          td.className = "muted center";
          td.textContent = "No active playback sessions.";
          tr.appendChild(td);
          tbody.appendChild(tr);
          return;
        }
        for (const s of sessions) {
          const tr = document.createElement("tr");
          tr.appendChild(cell(s.display_name || s.user_id));
          tr.appendChild(cell(s.title || s.item_id));
          const modeTd = document.createElement("td");
          const modeBadge = document.createElement("span");
          modeBadge.className = s.delivery_mode === "proxied" ? "badge ok" : "badge info";
          modeBadge.textContent = s.delivery_mode || "proxied";
          modeTd.appendChild(modeBadge);
          tr.appendChild(modeTd);
          tr.appendChild(cell(`${Number(s.progress_percent || 0).toFixed(1)}%`));
          tr.appendChild(cell(`${s.elapsed_seconds || 0}s`));
          const statusTd = document.createElement("td");
          const badge = document.createElement("span");
          if (s.in_grace_window) {
            badge.className = "badge warn";
            badge.textContent = "Grace Window";
          } else if (s.is_paused) {
            badge.className = "badge warn";
            badge.textContent = "Paused";
          } else if (s.source === "watch_state") {
            badge.className = "badge ok";
            badge.textContent = "Playing";
          } else {
            badge.className = "badge ok";
            badge.textContent = `Streaming (${s.active_connections || 0})`;
          }
          statusTd.appendChild(badge);
          tr.appendChild(statusTd);
          tbody.appendChild(tr);
        }
      } catch {
        // Ignore transient poll errors while offline/restarting.
      }
    };

    setInterval(refresh, interval);
  }
})();
