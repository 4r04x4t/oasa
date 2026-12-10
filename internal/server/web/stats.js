"use strict";

// Track statistics panel (track-stats). It is shown only when
// OASA_TRACK_STATS is on, and lists only the stations whose statistics are
// on (admins also see the others, to switch them on). It uses $, t,
// request, cell, button, notice, updateOptions, displayZone,
// setInstantInput and loadTimeline from app.js.
(() => {
  let config = null;
  let shown = null;

  function selected() {
    if (!config) return null;
    return config.stations.find((item) => String(item.id) === $("stats-station").value) || null;
  }

  function stationLabel(item) {
    let text = item.parent_id ? `${item.name} – ${t("Extra stream: {label}", { label: item.stream_label })}` : item.name;
    if (!item.enabled) text += " " + t("(statistics off)");
    return text;
  }

  // gapText writes a duration in seconds as "2 d 3 h", "4 h 05 min" or
  // "12 min".
  function gapText(seconds) {
    if (!seconds) return "–";
    const minutes = Math.round(seconds / 60);
    if (minutes < 60) return t("{n} min", { n: minutes });
    const hours = Math.floor(minutes / 60);
    if (hours < 48) return t("{h} h {m} min", { h: hours, m: String(minutes % 60).padStart(2, "0") });
    return t("{d} d {h} h", { d: Math.floor(hours / 24), h: hours % 24 });
  }

  function lengthText(seconds) {
    const total = Math.round(seconds);
    const h = Math.floor(total / 3600);
    const m = Math.floor((total % 3600) / 60);
    const s = String(total % 60).padStart(2, "0");
    return h ? `${h}:${String(m).padStart(2, "0")}:${s}` : `${m}:${s}`;
  }

  function trackText(track) {
    return track.artist ? `${track.artist} - ${track.title}` : track.title;
  }

  function query(extra) {
    const params = new URLSearchParams();
    if ($("stats-period").value === "custom") {
      if (!$("stats-from").value) throw new Error(t("Choose the first day."));
      params.set("from", $("stats-from").value);
      if ($("stats-to").value) params.set("to", $("stats-to").value);
    } else {
      params.set("period", $("stats-period").value);
    }
    for (const [key, value] of Object.entries(extra || {})) params.set(key, value);
    return params;
  }

  function fillOptions(item) {
    if ($("stats-options-form").contains(document.activeElement)) return;
    $("stats-enabled").checked = !!item.enabled;
    $("stats-strip").checked = !!item.strip_qualifiers;
    $("stats-min").value = String(item.min_seconds);
    $("stats-ignore").value = (item.ignore || []).join("\n");
  }

  function syncStation() {
    const item = selected();
    $("stats-off").hidden = !item || item.enabled;
    $("stats-load").disabled = !item || !item.enabled;
    $("stats-options").hidden = !config || !config.can_edit || !item;
    if (!item || !item.enabled || !shown || shown.station !== String(item.id)) {
      $("stats-results").hidden = true;
      shown = null;
    }
    if (item && config.can_edit) fillOptions(item);
  }

  async function loadConfig() {
    config = await request("/api/track-stats/settings");
    const visible = config.global_enabled && (config.can_edit || config.stations.length > 0);
    $("stats-section").hidden = !visible;
    if (!visible) return;
    updateOptions($("stats-station"), config.stations.map((item) => [String(item.id), stationLabel(item)]));
    syncStation();
  }

  function hoursChart(hours, zone) {
    const ns = "http://www.w3.org/2000/svg";
    const width = 480;
    const height = 150;
    const top = 10;
    const bottom = 20;
    const max = Math.max(1, ...hours);
    const svg = document.createElementNS(ns, "svg");
    svg.setAttribute("viewBox", `0 0 ${width} ${height}`);
    svg.setAttribute("role", "img");
    const summary = hours.map((n, hour) => `${String(hour).padStart(2, "0")}: ${n}`).join(", ");
    svg.setAttribute("aria-label", t("Plays by hour of day ({zone}): {summary}", { zone, summary }));
    const step = width / 24;
    hours.forEach((n, hour) => {
      const barHeight = Math.round((height - top - bottom) * n / max);
      const rect = document.createElementNS(ns, "rect");
      rect.setAttribute("class", "bar");
      rect.setAttribute("x", String(hour * step + 2));
      rect.setAttribute("y", String(height - bottom - barHeight));
      rect.setAttribute("width", String(step - 4));
      rect.setAttribute("height", String(barHeight));
      const title = document.createElementNS(ns, "title");
      title.textContent = t("{hour}:00–{next}:00: {n} plays", { hour: String(hour).padStart(2, "0"), next: String(hour + 1).padStart(2, "0"), n });
      rect.appendChild(title);
      svg.appendChild(rect);
      if (hour % 3 === 0) {
        const label = document.createElementNS(ns, "text");
        label.setAttribute("x", String(hour * step + step / 2));
        label.setAttribute("y", String(height - 5));
        label.setAttribute("text-anchor", "middle");
        label.setAttribute("aria-hidden", "true");
        label.textContent = String(hour).padStart(2, "0");
        svg.appendChild(label);
      }
    });
    return svg;
  }

  async function openTimeline(stationId, ms) {
    const select = $("station-select");
    if (!Array.from(select.options).some((option) => option.value === String(stationId))) throw new Error(t("Station not found"));
    if (select.value !== String(stationId)) {
      select.value = String(stationId);
      select.dispatchEvent(new Event("change"));
    }
    $("day").value = new Date(ms).toISOString().slice(0, 10);
    await loadTimeline();
    setInstantInput($("play-time"), ms);
    $("archive-heading").scrollIntoView();
    $("play-time").focus();
  }

  async function showPlays(stationId, track, zone) {
    const data = await request(`/api/stations/${stationId}/track-stats/plays?${query({ key: track.key, limit: "50" })}`);
    $("stats-plays-caption").textContent = t("Plays of {track} (newest first, at most 50)", { track: trackText(track) });
    const rows = $("stats-play-rows");
    rows.replaceChildren();
    for (const play of data.plays) {
      const ms = Math.round(play.start_epoch * 1000);
      const row = document.createElement("tr");
      cell(row, OasaTime.stamp(ms, zone, true)).title = play.start;
      cell(row, lengthText(play.duration_sec));
      cell(row, play.raw_text);
      cell(row, "").appendChild(button(t("Open in timeline"), () => openTimeline(stationId, ms)));
      rows.appendChild(row);
    }
    $("stats-plays").hidden = false;
    $("stats-plays").scrollIntoView({ block: "nearest" });
  }

  function render(stationId, data) {
    const zone = displayZone(data.station.timezone);
    const from = Date.parse(data.from);
    const to = Date.parse(data.to);
    $("stats-summary").textContent = t("{plays} plays of {unique} different tracks; the top 10 tracks are {share}% of the plays. Period: {range}.", {
      plays: data.plays, unique: data.unique_tracks, share: Math.round(data.top10_share * 100), range: OasaTime.range(from, to, zone)
    });
    const csv = new URLSearchParams(query({ format: "csv" }));
    const json = new URLSearchParams(query({ format: "json", download: "1" }));
    $("stats-csv").href = `/api/stations/${stationId}/track-stats?${csv}`;
    $("stats-json").href = `/api/stations/${stationId}/track-stats?${json}`;
    const tracks = $("stats-track-rows");
    tracks.replaceChildren();
    data.tracks.forEach((track, index) => {
      const row = document.createElement("tr");
      cell(row, index + 1);
      cell(row, trackText(track)).title = track.key;
      cell(row, track.plays);
      cell(row, OasaTime.stamp(Math.round(track.last_epoch * 1000), zone, false)).title = track.last_played;
      const gap = cell(row, gapText(track.average_gap_sec));
      if (track.minimum_gap_sec) gap.title = t("Shortest gap: {gap}", { gap: gapText(track.minimum_gap_sec) });
      cell(row, "").appendChild(button(t("Show plays"), () => showPlays(stationId, track, zone)));
      tracks.appendChild(row);
    });
    const artists = $("stats-artist-rows");
    artists.replaceChildren();
    data.artists.forEach((artist, index) => {
      const row = document.createElement("tr");
      cell(row, index + 1);
      cell(row, artist.artist);
      cell(row, artist.plays);
      cell(row, artist.tracks);
      artists.appendChild(row);
    });
    $("stats-hours-caption").textContent = t("Plays by hour of day ({zone})", { zone });
    $("stats-hours").replaceChildren(hoursChart(data.hours, zone));
    const days = $("stats-day-rows");
    days.replaceChildren();
    for (const day of data.days) {
      const row = document.createElement("tr");
      cell(row, day.day);
      cell(row, day.plays);
      days.appendChild(row);
    }
    $("stats-plays").hidden = true;
    $("stats-results").hidden = false;
    shown = { station: String(stationId) };
  }

  async function loadStats() {
    const item = selected();
    if (!item) throw new Error(t("Choose a station."));
    const data = await request(`/api/stations/${item.id}/track-stats?${query({ limit: "25" })}`);
    if (selected() !== item) return;
    render(item.id, data);
    if (!data.plays) notice(t("No counted plays in this period."));
  }

  async function saveOptions() {
    const item = selected();
    if (!item) throw new Error(t("Choose a station."));
    const ignore = $("stats-ignore").value.split("\n").map((line) => line.trim()).filter(Boolean);
    if (ignore.length > 20) throw new Error(t("At most 20 regular expressions."));
    await request(`/api/stations/${item.id}/track-stats/settings`, "POST", {
      enabled: $("stats-enabled").checked, strip_qualifiers: $("stats-strip").checked,
      min_seconds: Number($("stats-min").value), ignore
    });
    notice(t("Statistics settings saved."));
    $("stats-options-form").querySelector("button").focus();
    await loadConfig();
  }

  $("stats-station").addEventListener("change", syncStation);
  $("stats-period").addEventListener("change", () => { $("stats-custom").hidden = $("stats-period").value !== "custom"; });
  $("stats-load").addEventListener("click", () => { loadStats().catch((err) => notice(err.message)); });
  $("stats-options-form").addEventListener("submit", (event) => {
    event.preventDefault();
    saveOptions().catch((err) => notice(err.message));
  });

  // The panel loads whenever the application becomes visible (after login
  // or a page load with a session).
  const refreshConfig = () => {
    if (!$("app").hidden) loadConfig().catch(() => { $("stats-section").hidden = true; });
  };
  new MutationObserver(refreshConfig).observe($("app"), { attributes: true, attributeFilter: ["hidden"] });
  refreshConfig();
})();
