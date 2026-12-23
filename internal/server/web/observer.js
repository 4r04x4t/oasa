"use strict";
// Observed Icecast/SHOUTcast servers (icecast-observer). Runs after app.js
// and uses its helpers: $, t, request, cell, button, notice, stationList.

let observerData = null;
let observerSelected = null;
let observerPending = null;
let observerLoading = false;

function observerSparkline(points, hours) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", "spark");
  svg.setAttribute("viewBox", "0 0 120 24");
  svg.setAttribute("preserveAspectRatio", "none");
  svg.setAttribute("role", "img");
  const max = points.reduce((m, p) => Math.max(m, p[1]), 0);
  const label = points.length
    ? t("Listeners in the last {hours} hours, at most {max}", { hours, max })
    : t("No listener data yet");
  svg.setAttribute("aria-label", label);
  const title = document.createElementNS(ns, "title");
  title.textContent = label;
  svg.appendChild(title);
  if (points.length === 1) points = [[points[0][0] - 1, points[0][1]], points[0]];
  if (points.length) {
    const first = points[0][0];
    const span = Math.max(1, points[points.length - 1][0] - first);
    const line = document.createElementNS(ns, "polyline");
    line.setAttribute("points", points.map((p) => {
      const x = ((p[0] - first) / span) * 118 + 1;
      const y = 23 - (max ? (p[1] / max) * 22 : 0);
      return `${x.toFixed(1)},${y.toFixed(1)}`;
    }).join(" "));
    svg.appendChild(line);
  }
  return svg;
}

function observerFormat(m) {
  const parts = [];
  if (m.codec) parts.push(m.codec.toUpperCase());
  if (m.bitrate) parts.push(`${m.bitrate} kbit/s`);
  if (m.sample_rate) parts.push(`${m.sample_rate / 1000} kHz`);
  if (m.channels) parts.push(m.channels === 1 ? t("mono") : m.channels === 2 ? t("stereo") : t("{n} channels", { n: m.channels }));
  return parts.join(" · ");
}

function observerServerState(s) {
  if (!s.enabled) return t("Paused");
  if (s.last_error) {
    const text = t("Error: {error}", { error: t(s.last_error) });
    return s.failures > 1 ? text + " " + t("({n} errors in a row; polling backs off)", { n: s.failures }) : text;
  }
  if (s.last_ok_at) return t("OK, last read {time}", { time: formatStamp(s.last_ok_at, "UTC") });
  return t("Waiting for the first poll");
}

async function loadObserver() {
  if (observerLoading) return;
  observerLoading = true;
  try {
    observerData = await request("/api/observer");
    renderObserverServers();
    if (observerSelected) await loadObserverMounts(observerSelected);
  } finally { observerLoading = false; }
}

function renderObserverServers() {
  const data = observerData;
  $("observer-form").hidden = !data.can_edit;
  $("observer-state").textContent = data.polling ? "" : t("Observing servers is turned off in the settings; the servers are kept but not polled.");
  const rows = $("observer-rows");
  const refocus = redrawRows(rows);
  if (!refocus) return;
  if (!data.servers.length) {
    const row = document.createElement("tr");
    cell(row, t("No observed servers yet.")).colSpan = 4;
    rows.appendChild(row);
  }
  for (const s of data.servers) {
    const row = document.createElement("tr");
    row.dataset.key = String(s.id);
    const name = cell(row, s.label || s.base_url);
    const address = document.createElement("small");
    address.setAttribute("translate", "no");
    address.textContent = s.base_url + (s.kind && s.kind !== "auto" ? ` · ${s.kind}` : "");
    name.appendChild(address);
    if (s.declared) {
      const declared = document.createElement("small");
      declared.textContent = t("Declared in OASA_SERVERS");
      name.appendChild(declared);
    }
    cell(row, observerServerState(s));
    cell(row, t("{online} of {total} online, {listeners} listeners", { online: s.online, total: s.mounts, listeners: s.listeners }));
    const actions = cell(row, "");
    actions.appendChild(button(t("Show mounts"), () => loadObserverMounts(s.id)));
    if (data.can_edit) {
      actions.appendChild(button(t("Edit"), () => {
        const form = $("observer-form");
        form.dataset.edit = String(s.id);
        form.elements.base_url.value = s.base_url;
        form.elements.label.value = s.label;
        form.elements.interval.value = s.interval_seconds;
        form.elements.user_agent.value = s.user_agent;
        form.elements.enabled.checked = s.enabled;
        form.elements.base_url.focus();
      }));
      if (data.polling && s.enabled) {
        actions.appendChild(button(t("Poll now"), async () => {
          await request(`/api/observer/servers/${s.id}/poll`, "POST", {});
          notice(t("The server is polled in a moment."));
          setTimeout(() => loadObserver().catch((err) => notice(err.message)), 3000);
        }));
      }
      if (!s.declared) {
        actions.appendChild(button(t("Remove"), async () => {
          if (!confirm(t("Stop observing {name}? Its listener and title history is deleted; stations are kept.", { name: s.label || s.base_url }))) return;
          await request(`/api/observer/servers/${s.id}`, "DELETE");
          if (observerSelected === s.id) { observerSelected = null; $("observer-mounts").hidden = true; }
          notice(t("The server is no longer observed."));
          await loadObserver();
        }));
      }
    }
    rows.appendChild(row);
  }
  refocus();
}

function mainStations() {
  return (typeof stationList === "undefined" ? [] : stationList).filter((s) => !s.parent_id);
}

function slugFrom(text) {
  const slug = text.normalize("NFD").replace(/[̀-ͯ]/g, "").toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");
  return (slug || "observed").slice(0, 80);
}

function useMountAsStation(m) {
  const form = $("station-form");
  if (form.dataset.edit) resetStationForm();
  form.elements.stream_url.value = m.listen_url;
  form.elements.name.value = m.name || m.mount;
  form.elements.slug.value = slugFrom(m.name || m.mount);
  if (m.description) form.elements.description.value = m.description.slice(0, 2000);
  observerPending = { mount: m.id, url: m.listen_url };
  $("station-details").open = true;
  form.elements.name.focus();
  notice(t("The station form is filled in; check it and save. The station is then linked to this mount."));
}

document.addEventListener("oasa:station-saved", (event) => {
  const pending = observerPending;
  if (!pending || !event.detail.created || $("station-url").value !== pending.url) return;
  observerPending = null;
  request(`/api/observer/mounts/${pending.mount}/link`, "POST", { station_id: event.detail.id, title_source: "stream" })
    .then(() => { if (observerSelected) return loadObserverMounts(observerSelected); })
    .catch((err) => notice(err.message));
});

async function loadObserverMounts(id) {
  const data = await request(`/api/observer/servers/${id}/mounts`);
  observerSelected = id;
  const box = $("observer-mounts");
  box.hidden = false;
  $("observer-mounts-heading").textContent = t("Mounts of {name}", { name: data.server.label || data.server.base_url });
  $("observer-mounts-note").textContent = t("Titles come from the status page every {seconds} seconds, so a title change is seen up to that much later.", { seconds: data.server.interval_seconds });
  const rows = $("observer-mount-rows");
  const refocus = redrawRows(rows);
  if (!refocus) return;
  if (!data.mounts.length) {
    const row = document.createElement("tr");
    cell(row, t("No mounts seen yet.")).colSpan = 5;
    rows.appendChild(row);
    return;
  }
  const byId = new Map(data.mounts.map((m) => [m.id, m]));
  const grouped = data.groups.length > 1 || data.groups.some((g) => g.mount_ids.length > 1);
  for (const group of data.groups) {
    if (grouped) {
      const head = document.createElement("tr");
      head.className = "observer-group";
      const th = document.createElement("th");
      th.scope = "colgroup";
      th.colSpan = 5;
      th.textContent = group.channel;
      head.appendChild(th);
      rows.appendChild(head);
    }
    for (const mountId of group.mount_ids) {
      const m = byId.get(mountId);
      if (m) rows.appendChild(observerMountRow(m, data.spark_hours));
    }
  }
  refocus();
}

function observerMountRow(m, hours) {
  const row = document.createElement("tr");
  row.dataset.key = String(m.id);
  if (!m.online) row.className = "observer-offline";
  const name = cell(row, m.name || m.mount);
  const path = document.createElement("small");
  path.setAttribute("translate", "no");
  path.textContent = m.listen_url || m.mount;
  name.appendChild(path);
  if (!m.online) {
    const offline = document.createElement("small");
    offline.textContent = t("Offline since {time}", { time: formatStamp(m.last_seen, "UTC") });
    name.appendChild(offline);
  }
  for (const link of m.links) {
    const linked = document.createElement("small");
    linked.textContent = t("Linked station: {name}", { name: link.station_name }) +
      (link.title_source === "status" ? " · " + t("titles from the status page only") : "");
    name.appendChild(linked);
  }
  const listeners = cell(row, m.online ? String(m.listeners) + " " : "– ");
  listeners.appendChild(observerSparkline(m.spark, hours));
  if (m.peak) {
    const peak = document.createElement("small");
    peak.textContent = t("Peak {n}", { n: m.peak });
    listeners.appendChild(peak);
  }
  cell(row, m.title || t("Unknown"));
  cell(row, observerFormat(m) || "–");
  const actions = cell(row, "");
  actions.className = "observer-actions";
  if (observerData && observerData.can_edit && m.listen_url) {
    actions.appendChild(button(t("Add as station"), () => useMountAsStation(m)));
    const select = document.createElement("select");
    select.setAttribute("aria-label", t("Station for {mount}", { mount: m.name || m.mount }));
    const none = document.createElement("option");
    none.value = "";
    none.textContent = t("Choose a station");
    select.appendChild(none);
    for (const station of mainStations()) {
      const option = document.createElement("option");
      option.value = String(station.id);
      option.textContent = station.name;
      select.appendChild(option);
    }
    const chosen = () => {
      if (!select.value) throw new Error(t("Choose a station first."));
      return Number(select.value);
    };
    actions.append(select, button(t("Add as extra stream"), async () => {
      const parent = chosen();
      const label = [m.codec ? m.codec.toUpperCase() : "", m.bitrate ? `${m.bitrate}k` : ""].filter(Boolean).join(" ") || "observed";
      const created = await request(`/api/stations/${parent}/streams`, "POST", { label, stream_url: m.listen_url });
      await request(`/api/observer/mounts/${m.id}/link`, "POST", { station_id: created.id, title_source: "stream" });
      notice(t("Extra stream added; it records in parallel and starts and stops with the station."));
      if (typeof loadStations === "function") await loadStations();
      await loadObserverMounts(observerSelected);
    }), button(t("Link titles"), async () => {
      await request(`/api/observer/mounts/${m.id}/link`, "POST", { station_id: chosen(), title_source: "stream" });
      notice(t("Linked: this mount's title changes are added to the station's track history."));
      await loadObserverMounts(observerSelected);
    }));
    if (observerData.title_only) {
      actions.appendChild(button(t("Collect titles only"), async () => {
        const name = m.name || m.mount;
        if (!confirm(t("Create a station that only collects the titles of {name} from the status page, without opening the audio?", { name }))) return;
        const created = await request(`/api/observer/mounts/${m.id}/collect-titles`, "POST", { name, slug: slugFrom(name) + "-titles" });
        notice(t("Title-only station created with the identifier {slug}.", { slug: created.slug }));
        if (typeof loadStations === "function") await loadStations();
        await loadObserverMounts(observerSelected);
      }));
    }
    for (const link of m.links) {
      actions.appendChild(button(t("Unlink {name}", { name: link.station_name }), async () => {
        await request(`/api/observer/mounts/${m.id}/unlink`, "POST", { station_id: link.station_id });
        await loadObserverMounts(observerSelected);
      }));
    }
  }
  const exports = document.createElement("small");
  [["samples", "csv", "Listeners (CSV)"], ["samples", "json", "Listeners (JSON)"], ["titles", "csv", "Titles (CSV)"], ["titles", "json", "Titles (JSON)"]]
    .forEach(([what, format, text], index) => {
      const link = document.createElement("a");
      link.href = `/api/observer/mounts/${m.id}/export?what=${what}&format=${format}`;
      link.textContent = t(text);
      if (index) exports.append(" · ");
      exports.appendChild(link);
    });
  actions.appendChild(exports);
  return row;
}

$("observer-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  try {
    const ua = form.elements.user_agent.value.trim();
    if (!/^[ -~]{0,256}$/.test(ua)) throw new Error(t("The User-Agent may contain only printable ASCII characters, at most 256."));
    const editing = form.dataset.edit;
    const saved = await request(editing ? `/api/observer/servers/${editing}` : "/api/observer/servers", "POST", {
      base_url: form.elements.base_url.value.trim(), label: form.elements.label.value.trim(),
      interval_seconds: Number(form.elements.interval.value), enabled: form.elements.enabled.checked, user_agent: ua
    });
    form.reset();
    delete form.dataset.edit;
    notice(t("Server saved as {address}; it is polled in a moment.", { address: saved.base_url }));
    await loadObserver();
  } catch (err) { notice(err.message); }
});

$("observer-cancel").addEventListener("click", () => {
  const form = $("observer-form");
  form.reset();
  delete form.dataset.edit;
});

$("observer-details").addEventListener("toggle", () => {
  if ($("observer-details").open) loadObserver().catch((err) => notice(err.message));
});

setInterval(() => {
  if ($("observer-details").open && !$("app").hidden) loadObserver().catch(() => {});
}, 30000);

// ---- Stream finder: "Show all mounts on this server" ----

function observerMountsButton(url) {
  return button(t("Show all mounts on this server"), () => showServerMounts(url));
}

async function showServerMounts(url) {
  let box = $("finder-mounts");
  if (!box) {
    box = document.createElement("div");
    box.id = "finder-mounts";
    $("finder-results").appendChild(box);
  }
  box.textContent = t("Reading the server's status page…");
  let data;
  try { data = await request("/api/observer/discover", "POST", { url }); }
  catch (err) { box.textContent = err.message; return; }
  box.replaceChildren();
  const heading = document.createElement("p");
  heading.textContent = t("Mounts on {address}:", { address: data.base_url });
  box.appendChild(heading);
  box.appendChild(button(t("Observe this server"), async () => {
    await request("/api/observer/servers", "POST", { base_url: data.base_url, label: "", interval_seconds: 30, enabled: true, user_agent: "" });
    notice(t("The server is now observed; see Observed servers."));
    if ($("observer-details").open) await loadObserver();
  }));
  if (!data.groups.length) {
    const empty = document.createElement("p");
    empty.textContent = t("No mounts are online.");
    box.appendChild(empty);
  }
  for (const group of data.groups) {
    const title = document.createElement("p");
    const strong = document.createElement("strong");
    strong.textContent = group.channel;
    title.appendChild(strong);
    const list = document.createElement("ul");
    list.className = "observer-mounts-list";
    for (const m of group.variants) {
      const item = document.createElement("li");
      const address = document.createElement("code");
      address.textContent = m.listen_url;
      const details = document.createElement("small");
      details.textContent = [observerFormat(m), t("{n} listeners", { n: m.listeners }), m.title].filter(Boolean).join(" · ");
      item.append(address, details, button(t("Use"), () => {
        const form = $("station-form");
        form.elements.stream_url.value = m.listen_url;
        if (!form.elements.name.value && m.name) form.elements.name.value = m.name;
        notice(t("Stream address filled in; save the station."));
        form.elements.stream_url.focus();
      }));
      if (!$("extra-stream").hidden) {
        item.appendChild(button(t("Add as extra stream"), () => {
          $("extra-url").value = m.listen_url;
          $("extra-label").value = [m.codec ? m.codec.toUpperCase() : "", m.bitrate ? `${m.bitrate}k` : ""].filter(Boolean).join(" ") || "extra";
          $("extra-label").focus();
        }));
      }
      list.appendChild(item);
    }
    box.append(title, list);
  }
}
