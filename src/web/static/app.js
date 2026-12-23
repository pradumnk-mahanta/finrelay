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
          body: JSON.stringify({ internal_url: urlInput.value }),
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
