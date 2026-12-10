"use strict";

const $ = (id) => document.getElementById(id);
let authenticated = false;
let playback = null;
let playGeneration = 0;
let lastTrackSecond = -1;
let polling = false;
let dailyRules = [];
let stationList = [];
let dailyConfigured = false;
// Times are shown and typed in the station's time zone, or in UTC; the
// choice is remembered per browser.
let timeMode = "station";
try { if (localStorage.getItem("oasa-time-mode") === "utc") timeMode = "utc"; } catch { /* storage unavailable */ }
let lastTimeline = null;
let inputZone = "UTC";
const warnedZones = new Set();

// Translations: English is the source text. Other languages are loaded as a
// dictionary keyed by the English text; keys containing {0}, {1}… also
// match server messages that embed values.
const language = (() => {
  let saved = null;
  try { saved = localStorage.getItem("oasa-language"); } catch { /* storage unavailable */ }
  return saved === "en" || saved === "hu" ? saved : document.documentElement.lang === "hu" ? "hu" : "en";
})();
let dictionary = {};
let templates = [];

function fill(text, vars) {
  return vars ? text.replace(/\{(\w+)\}/g, (match, key) => (key in vars ? String(vars[key]) : match)) : text;
}

function t(text, vars) {
  if (text == null) return "";
  let out = dictionary[text];
  if (out === undefined) {
    out = text;
    for (const [pattern, value] of templates) {
      const match = pattern.exec(text);
      if (match) { out = value.replace(/\{(\d+)\}/g, (_, index) => t(match[Number(index) + 1])); break; }
    }
  }
  return fill(out, vars);
}

function translatePage() {
  document.documentElement.lang = language;
  if (language === "en") return;
  const walker = document.createTreeWalker(document, NodeFilter.SHOW_TEXT);
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    const parent = node.parentElement;
    if (!parent || parent.closest("[translate=no], script, style")) continue;
    const text = node.nodeValue.trim();
    if (text && dictionary[text] !== undefined) {
      node.nodeValue = node.nodeValue.match(/^\s*/)[0] + dictionary[text] + node.nodeValue.match(/\s*$/)[0];
    }
  }
  for (const attribute of ["placeholder", "aria-label", "title"]) {
    for (const element of document.querySelectorAll(`[${attribute}]`)) {
      const text = element.getAttribute(attribute);
      if (dictionary[text] !== undefined) element.setAttribute(attribute, dictionary[text]);
    }
  }
}

async function loadLanguage() {
  $("language").value = language;
  $("language").addEventListener("change", () => {
    try { localStorage.setItem("oasa-language", $("language").value); } catch { /* storage unavailable */ }
    location.reload();
  });
  if (language !== "en") {
    try {
      const response = await fetch(`/assets/i18n/${language}.json`, { credentials: "same-origin" });
      if (response.ok) dictionary = await response.json();
    } catch { dictionary = {}; }
    const escape = (text) => text.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    templates = Object.keys(dictionary).filter((key) => /\{\d+\}/.test(key)).map((key) =>
      [new RegExp("^" + key.split(/\{\d+\}/).map(escape).join("(.*?)") + "$", "s"), dictionary[key]]);
  }
  translatePage();
}

function notice(text) {
  if ($("notice").textContent !== text) $("notice").textContent = text;
}

function showLogin() {
  authenticated = false;
  $("app").hidden = true;
  $("login-section").hidden = false;
  $("audio").pause();
  playback = null;
  playGeneration++;
}

async function request(path, method = "GET", body) {
  const options = { method, credentials: "same-origin" };
  if (body !== undefined) {
    options.headers = { "Content-Type": "application/json" };
    options.body = JSON.stringify(body);
  }
  const response = await fetch(path, options);
  let data;
  try { data = await response.json(); } catch { data = {}; }
  if (!response.ok) {
    if (response.status === 401) showLogin();
    throw new Error(data.detail ? t(data.detail) : t("Request failed ({status}).", { status: response.status }));
  }
  return data;
}

function cell(row, value) {
  const td = document.createElement("td");
  td.textContent = value == null ? "" : String(value);
  row.appendChild(td);
  return td;
}

function button(text, fn) {
  const el = document.createElement("button");
  el.type = "button";
  el.textContent = text;
  el.addEventListener("click", () => { Promise.resolve().then(fn).catch((err) => notice(err.message)); });
  return el;
}

// ---- Time zones (helpers in time.js) ----

function zoneOf(stationId) {
  const station = stationList.find((item) => String(item.id) === String(stationId));
  return (station && station.timezone) || "UTC";
}

// displayZone is the zone times are shown and typed in: UTC in UTC mode or
// when the browser does not know the station's zone.
function displayZone(stationZone) {
  if (timeMode === "utc" || !stationZone || stationZone === "UTC") return "UTC";
  if (OasaTime.supported(stationZone)) return stationZone;
  if (!warnedZones.has(stationZone)) {
    warnedZones.add(stationZone);
    notice(t("This browser does not know the time zone {zone}; times are shown in UTC.", { zone: stationZone }));
  }
  return "UTC";
}

// zoneInput writes an instant as a datetime-local value in zone.
function zoneInput(date, zone) {
  return OasaTime.wall(date.getTime(), zone);
}

// zoneISO reads a datetime-local value typed in zone as a UTC ISO time.
function zoneISO(value, zone) {
  const result = OasaTime.toUTC(value, zone);
  if (result.ok) return result.iso;
  if (result.reason === "nonexistent") throw new Error(t("This time does not exist in {zone} because of a clock change.", { zone }));
  if (result.reason === "ambiguous") throw new Error(t("This time occurs twice in {zone} because of a clock change; switch to UTC to choose one.", { zone }));
  throw new Error(t("Invalid time."));
}

// setInstantInput and readInstantInput are the only writers and readers of
// the time inputs, which are typed in inputZone.
function setInstantInput(input, ms) {
  input.value = Number.isFinite(ms) ? OasaTime.wall(ms, inputZone) : "";
}

function readInstantInput(input) {
  const result = OasaTime.toUTC(input.value, inputZone);
  return result.ok ? Date.parse(result.iso) : NaN;
}

function formatStamp(iso, zone) {
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? String(iso) : OasaTime.stamp(ms, zone, true);
}

const timeInputs = ["play-time", "clip-start", "clip-end", "transcript-start", "transcript-end"];

function updateZoneHints() {
  const zone = inputZone;
  let at = Date.now();
  if (lastTimeline && lastTimeline.segments.length && String(lastTimeline.station.id) === $("station-select").value) {
    at = Date.parse(lastTimeline.segments[0].start_time);
  }
  const offset = OasaTime.offsetLabel(OasaTime.offsetMinutes(at, zone));
  $("time-zone-note").textContent = zone === "UTC" ? t("Times are shown in UTC.")
    : t("Times are shown in {zone} ({offset}). The day filter and the daily archive use UTC days.", { zone, offset });
  for (const hint of document.querySelectorAll(".zone-hint")) hint.textContent = zone === "UTC" ? "UTC" : `${zone} (${offset})`;
}

// rezoneInputs keeps the same instants in the time inputs when the zone
// they are typed in changes; a value that cannot be converted is cleared.
function rezoneInputs(oldZone, newZone) {
  if (oldZone === newZone) return;
  for (const id of timeInputs) {
    const input = $(id);
    if (!input.value) continue;
    const result = OasaTime.toUTC(input.value, oldZone);
    input.value = result.ok ? OasaTime.wall(Date.parse(result.iso), newZone) : "";
  }
}

// syncInputZone follows the selected station and the display mode.
function syncInputZone() {
  const zone = displayZone(zoneOf($("station-select").value));
  rezoneInputs(inputZone, zone);
  const changed = zone !== inputZone;
  inputZone = zone;
  updateZoneHints();
  // A station saved with another zone re-renders its loaded timeline.
  if (changed && lastTimeline && String(lastTimeline.station.id) === $("station-select").value) {
    lastTimeline.station.timezone = zoneOf(lastTimeline.station.id);
    renderTimeline(lastTimeline);
  }
}

// canonicalZone sends the browser's spelling of a zone name when it knows
// it; otherwise the server decides.
function canonicalZone(value) {
  const zone = String(value || "").trim();
  if (zone === "") return "UTC";
  if (!OasaTime.supported(zone)) return zone;
  try { return new Intl.DateTimeFormat("en", { timeZone: zone }).resolvedOptions().timeZone; } catch { return zone; }
}

function placeText(location) {
  if (!location) return "";
  return [location.name, location.country].filter(Boolean).join(", ");
}

function updateOptions(select, items) {
  const before = select.value;
  const fingerprint = JSON.stringify(items);
  if (select.dataset.options === fingerprint) return;
  select.replaceChildren();
  for (const [value, text] of items) {
    const option = document.createElement("option");
    option.value = value;
    option.textContent = text;
    select.appendChild(option);
  }
  select.dataset.options = fingerprint;
  if (items.some(([value]) => value === before)) select.value = before;
}

function codecName(codec, profile) {
  const name = (codec || "").toUpperCase();
  return profile && profile !== "LC" ? `${name} (${profile})` : name;
}

function describeSource(source) {
  const parts = [codecName(source.codec, source.profile)];
  if (source.bit_rate) parts.push(`${Math.round(source.bit_rate / 1000)} kbit/s`);
  if (source.channels) parts.push(source.channels === 1 ? t("mono") : t("{n} channels", { n: source.channels }));
  if (source.sample_rate) parts.push(`${(source.sample_rate / 1000).toLocaleString(language === "hu" ? "hu-HU" : "en-GB")} kHz`);
  const decision = source.decision === "copy" ? t("bit-identical copy") : source.decision;
  return `${parts.join(", ")} → ${decision}`;
}

function formatBytes(bytes) {
  if (!bytes) return "0 MiB";
  return bytes >= 1073741824 ? `${(bytes / 1073741824).toFixed(1)} GiB` : `${(bytes / 1048576).toFixed(1)} MiB`;
}

function formatDay(value) {
  return value ? value.slice(0, 10) : "–";
}

async function loadRetention() {
  const data = await request("/api/retention");
  let mode = data.delete_enabled
    ? t("Deletion enabled: older recordings of stations with the rule turned on are deleted hourly.")
    : t("Preview only: the operator has not enabled deletion (OASA_RETENTION_DELETE), so nothing is deleted.");
  if (data.deleted_files) mode += " " + t("{files} files deleted so far, {bytes} freed.", { files: data.deleted_files, bytes: formatBytes(data.freed_bytes) });
  if (data.last_pass && data.last_pass.failed) mode += " " + t("The last pass ended with an error; details are in the server log.");
  $("retention-mode").textContent = mode;
  const rows = $("retention-rows");
  rows.replaceChildren();
  for (const station of data.stations) {
    const row = document.createElement("tr");
    cell(row, station.name);
    cell(row, t(station.enabled ? "{days} days, on" : "{days} days, off", { days: station.keep_days }));
    cell(row, station.candidates ? t("{n} segments, {bytes} ({from} – {to})", { n: station.candidates, bytes: formatBytes(station.candidate_bytes), from: formatDay(station.oldest_start), to: formatDay(station.newest_end) }) : t("none"));
    cell(row, station.protected ? t("{n} segments, {bytes}", { n: station.protected, bytes: formatBytes(station.protected_bytes) }) : "–");
    const notes = [];
    if (!station.enabled && station.candidates) notes.push(t("would be deleted if turned on"));
    if (station.missing_files) notes.push(t("{n} missing files (not removed from the index)", { n: station.missing_files }));
    if (station.skipped) notes.push(t("{n} skipped", { n: station.skipped }));
    cell(row, notes.join("; ") || "–");
    rows.appendChild(row);
  }
}

function profileOptions() {
  return [["copy", t("Copy unchanged (bit-identical)")], ["efficient", t("Efficient: MP3 to Opus, others copied")], ["lossless", t("Lossless: copy, or FLAC if not copyable")], ["auto", t("Automatic (original if possible)")], ["auto-compact", t("Automatic, space-saving")], ["music-64", t("Music 64k")], ["music-96", t("Music 96k")], ["music-128", t("Music 128k")], ["speech-mono-24", t("Speech 24k")], ["speech-mono-32", t("Speech 32k")], ["legacy", t("Station form settings")]];
}

// Main stations first, each followed by its extra streams.
function groupStreams(stations) {
  const children = new Map();
  for (const station of stations) {
    if (station.parent_id) children.set(station.parent_id, [...(children.get(station.parent_id) || []), station]);
  }
  const ordered = [];
  for (const station of stations) {
    if (station.parent_id && stations.some((other) => other.id === station.parent_id)) continue;
    ordered.push(station, ...(children.get(station.id) || []));
  }
  return ordered;
}

async function loadStations() {
  const data = await request("/api/stations");
  const rows = $("station-rows");
  stationList = data.stations;
  updateOptions($("extra-profile"), profileOptions());
  updateOptions($("station-select"), data.stations.map((station) => [String(station.id), station.name]));
  syncInputZone();
  if (rows.contains(document.activeElement)) return;
  rows.replaceChildren();
  for (const station of groupStreams(data.stations)) {
    const row = document.createElement("tr");
    if (station.parent_id) {
      row.className = "extra-stream";
      cell(row, "↳ " + t("Extra stream: {label}", { label: station.stream_label }));
    } else {
      cell(row, station.name);
    }
    const where = [placeText(station.location), station.timezone && station.timezone !== "UTC" ? station.timezone : ""].filter(Boolean);
    if (where.length) {
      const zone = document.createElement("small");
      zone.className = "station-zone";
      zone.setAttribute("translate", "no");
      zone.textContent = " · " + where.join(" · ");
      row.firstChild.appendChild(zone);
    }
    const status = cell(row, t(station.recorder_error || station.recorder_state || "unknown"));
    if (station.source) {
      const source = document.createElement("small");
      source.className = "source-format";
      source.textContent = " " + t("Source: {source}", { source: describeSource(station.source) });
      status.appendChild(source);
    }
    if (station.user_agent) {
      const custom = document.createElement("small");
      custom.className = "source-format";
      custom.textContent = " · " + t("Custom User-Agent");
      status.appendChild(custom);
    }
    if (station.declared) {
      const declared = document.createElement("small");
      declared.className = "source-format";
      declared.textContent = " · " + t("Declared in OASA_STATIONS");
      status.appendChild(declared);
    }
    const track = station.current_track && station.current_track.raw_text;
    cell(row, track || (station.metadata_error ? t("Not available: {error}", { error: t(station.metadata_error) }) : t("Unknown")));
    const actions = cell(row, "");
    actions.appendChild(button(station.is_recording ? t("Stop recording") : t("Start recording"), async () => {
      await request(`/api/stations/${station.id}/${station.is_recording ? "stop" : "start"}`, "POST", {});
      notice(t("Action accepted."));
      await loadStations();
    }));
    const profile = document.createElement("select");
    profile.setAttribute("aria-label", t("{name} recording profile", { name: station.name }));
    for (const [value, label] of profileOptions()) {
      const option = document.createElement("option");
      option.value = value;
      option.textContent = label;
      profile.appendChild(option);
    }
    profile.value = station.profile;
    actions.append(profile, button(t("Save profile"), async () => {
      await request(`/api/stations/${station.id}/profile`, "POST", { profile: profile.value });
      notice(t("Profile saved. Recording must be stopped for the change to apply."));
      await loadStations();
    }));
    actions.appendChild(button(t("Edit"), () => {
      const form = $("station-form");
      form.dataset.edit = String(station.id);
      for (const key of ["name", "slug", "stream_url", "description", "mode", "transcode_codec", "bitrate", "segment_minutes", "retention_days"]) {
        form.elements[key].value = station[key];
      }
      form.elements.user_agent.value = station.user_agent || "";
      form.elements.timezone.value = !station.timezone || station.timezone === "UTC" ? "" : station.timezone;
      const location = station.location || {};
      form.elements.location.value = location.name || "";
      form.elements.country.value = location.country || "";
      form.elements.latitude.value = location.lat == null ? "" : String(location.lat);
      form.elements.longitude.value = location.lon == null ? "" : String(location.lon);
      form.elements.auto_start.checked = station.auto_start;
      form.elements.retention_enabled.checked = station.retention_enabled;
      $("station-declared-note").hidden = !station.declared;
      form.dataset.retentionWas = station.retention_enabled ? "1" : "";
      form.elements.slug.readOnly = true;
      $("extra-stream").hidden = Boolean(station.parent_id);
      $("station-details").open = true;
      form.elements.name.focus();
    }));
    rows.appendChild(row);
  }
}

async function loadTimeline() {
  const station = $("station-select").value;
  if (!station) throw new Error(t("Choose a station."));
  const params = new URLSearchParams({ station_id: station });
  if ($("day").value) params.set("date", $("day").value);
  const data = await request(`/api/timeshift/timeline?${params}`);
  if ($("station-select").value !== station) return;
  data.params = params.toString();
  lastTimeline = data;
  renderTimeline(data);
}

// renderTimeline draws a loaded timeline in the current display zone; it is
// called again without refetching when the zone or mode changes.
function renderTimeline(data) {
  if (!data) return;
  const zone = displayZone(data.station.timezone);
  const params = new URLSearchParams(data.params);
  updateOptions($("publish-segment"), data.segments.filter((segment) => segment.publishable)
    .map((segment) => [String(segment.id), OasaTime.range(Date.parse(segment.start_time), Date.parse(segment.end_time), zone)]));
  const txtParams = new URLSearchParams(params);
  txtParams.set("format", "txt");
  const csvParams = new URLSearchParams(params);
  csvParams.set("format", "csv");
  $("tracks-txt").href = `/api/timeshift/tracks/export?${txtParams}`;
  $("tracks-csv").href = `/api/timeshift/tracks/export?${csvParams}`;
  $("timeline-summary").textContent = t("{n} segments; {seconds} seconds.", { n: data.total_segments, seconds: Math.round(data.total_duration_sec) });
  const segmentRows = $("segment-rows");
  segmentRows.replaceChildren();
  for (const segment of data.segments) {
    const start = new Date(segment.start_time);
    const end = new Date(segment.end_time);
    const row = document.createElement("tr");
    cell(row, formatStamp(segment.start_time, zone)).title = segment.start_time;
    cell(row, formatStamp(segment.end_time, zone)).title = segment.end_time;
    const actions = cell(row, "");
    if (!Number.isNaN(start.getTime()) && !Number.isNaN(end.getTime())) {
      actions.append(button(t("Play"), () => { setInstantInput($("play-time"), start.getTime()); }),
        button(t("Start"), () => { setInstantInput($("clip-start"), start.getTime()); }),
        button(t("End"), () => { setInstantInput($("clip-end"), end.getTime()); }));
    }
    segmentRows.appendChild(row);
  }
  const rows = $("track-rows");
  rows.replaceChildren();
  for (const track of data.tracks) {
    const date = new Date(track.timestamp_epoch * 1000);
    const row = document.createElement("tr");
    const stampCell = cell(row, Number.isNaN(date.getTime()) ? track.timestamp : OasaTime.stamp(date.getTime(), zone, true));
    if (!Number.isNaN(date.getTime())) stampCell.title = date.toISOString();
    cell(row, track.raw_text || t("Unknown"));
    const actions = cell(row, "");
    if (!Number.isNaN(date.getTime())) {
      actions.append(button(t("Start"), () => { setInstantInput($("clip-start"), date.getTime()); }),
        button(t("End"), () => { setInstantInput($("clip-end"), date.getTime()); }),
        button(t("Play"), () => { setInstantInput($("play-time"), date.getTime()); }));
    }
    rows.appendChild(row);
  }
  if (data.tracks_truncated) notice(t("The track list is limited to the first 1000 entries shown."));
  updateZoneHints();
}

async function playAt(target) {
  const station = $("station-select").value;
  if (!station) throw new Error(t("Choose a station."));
  const generation = ++playGeneration;
  const params = new URLSearchParams({ station_id: station, target_time: target });
  const result = await request(`/api/timeshift/resolve?${params}`);
  if (generation !== playGeneration) return;
  playback = { station, start: Date.parse(result.start_time), end: result.end_time, generation };
  lastTrackSecond = -1;
  const audio = $("audio");
  audio.src = result.stream_url;
  audio.onloadedmetadata = () => {
    if (!playback || playback.generation !== generation) return;
    audio.currentTime = result.offset_seconds;
    audio.play().catch(() => notice(t("Use the audio player's button to start playback.")));
  };
  audio.load();
  showTrack(result);
}

function showTrack(result) {
  const raw = result.track && result.track.raw_text;
  const text = raw ? t("Playing: {title}", { title: raw }) : t("The title of the programme being played is unknown.");
  if ($("playing-track").textContent !== text) $("playing-track").textContent = text;
}

async function updatePlayingTrack() {
  if (!playback || !Number.isFinite($("audio").currentTime)) return;
  const second = Math.floor($("audio").currentTime);
  if (second === lastTrackSecond) return;
  lastTrackSecond = second;
  const current = playback;
  const target = new Date(current.start + $("audio").currentTime * 1000).toISOString();
  const params = new URLSearchParams({ station_id: current.station, target_time: target });
  try {
    const result = await request(`/api/timeshift/resolve?${params}`);
    if (playback === current && Math.floor($("audio").currentTime) === second) showTrack(result);
  } catch (err) {
    if (playback === current) notice(err.message);
  }
}

async function loadClips() {
  const data = await request("/api/exports");
  const rows = $("clip-rows");
  const available = [];
  const preserveRows = rows.contains(document.activeElement);
  if (!preserveRows) rows.replaceChildren();
  for (const job of data.jobs) {
    const row = document.createElement("tr");
    cell(row, job.title || job.output_filename || job.id);
    cell(row, t(job.error_msg || job.status));
    const actions = cell(row, "");
    if (job.status === "completed") {
      available.push([job.id, job.title || job.output_filename || job.id]);
      const link = document.createElement("a");
      link.href = `/api/exports/${encodeURIComponent(job.id)}/download`;
      link.textContent = t("Download");
      actions.append(link, " ", button(t("Share (24 hours)"), async () => {
        const share = await request(`/api/exports/${encodeURIComponent(job.id)}/share`, "POST", { ttl_seconds: 86400 });
        const link = document.createElement("a");
        link.href = new URL(share.path, location.origin).href;
        link.textContent = link.href;
        $("share-result").replaceChildren(t("Shareable link:") + " ", link);
      }));
    }
    if (!preserveRows) rows.appendChild(row);
  }
  updateOptions($("publish-clip"), available);
}

async function loadTranscripts() {
  const data = await request("/api/transcripts");
  const engines = data.engines || [];
  const form = $("transcript-form");
  form.hidden = engines.length === 0;
  $("transcript-engines").textContent = engines.length === 0 ? t("Transcription is not configured.")
    : t("Available: {engines}.", { engines: engines.map((engine) => engine.external ? t("external provider") : t("local (audio stays on this machine)")).join(", ") });
  updateOptions($("transcript-engine"), engines.map((engine) => [engine.name, engine.external ? t("External provider") : t("Local")]));
  $("transcript-warning").hidden = !engines.some((engine) => engine.name === $("transcript-engine").value && engine.external);
  const rows = $("transcript-rows");
  if (rows.contains(document.activeElement)) return;
  rows.replaceChildren();
  for (const job of data.jobs) {
    const row = document.createElement("tr");
    const start = Date.parse(job.start_time);
    const end = Date.parse(job.end_time);
    cell(row, Number.isNaN(start) || Number.isNaN(end) ? `${job.start_time} – ${job.end_time}`
      : OasaTime.range(start, end, displayZone(zoneOf(job.station_id))));
    cell(row, job.engine === "local" ? t("Local") : t("External"));
    const progress = job.status === "completed" ? t("done") : `${t(job.status)} (${job.chunks_done}/${job.chunks_total})`;
    cell(row, job.error ? `${progress}: ${t(job.error)}` : progress);
    const actions = cell(row, "");
    if (job.status === "completed") {
      for (const format of ["txt", "srt", "vtt"]) {
        const link = document.createElement("a");
        link.href = `/api/transcripts/${encodeURIComponent(job.id)}/download?format=${format}`;
        link.textContent = format.toUpperCase();
        actions.append(link, " ");
      }
    }
    if (job.status === "interrupted" || job.status === "failed") {
      actions.append(button(t("Resume"), async () => {
        if (job.engine !== "local" && !confirm(t("Resuming sends the audio to the external provider again. Continue?"))) return;
        await request(`/api/transcripts/${encodeURIComponent(job.id)}/resume`, "POST", {});
        await loadTranscripts();
      }));
    }
    if (job.status !== "running") {
      actions.append(button(t("Delete"), async () => {
        if (!confirm(t("Delete the transcript? The recording is kept."))) return;
        await request(`/api/transcripts/${encodeURIComponent(job.id)}`, "DELETE");
        await loadTranscripts();
      }));
    }
    rows.appendChild(row);
  }
}

async function loadPublishing() {
  const data = await request("/api/archiveorg/jobs");
  $("publish-state").textContent = data.configured ? t("Publishing is configured.") : t("Archive.org is not configured on the server.");
  for (const field of $("publish-form").querySelectorAll("input,textarea,select,button")) field.disabled = !data.configured;
  const rows = $("publish-rows");
  rows.replaceChildren();
  for (const job of data.jobs) {
    const row = document.createElement("tr");
    cell(row, job.item_id);
    cell(row, job.title);
    cell(row, job.error ? `${t(job.status)}: ${t(job.error)}` : t(job.status));
    rows.appendChild(row);
  }
}

async function loadHealth() {
  const data = await request("/api/health");
  let text = t("The service is available.");
  if (data.storage_status === "unknown") text += " " + t("Free storage cannot be checked.");
  else {
    text += " " + t("Free storage: {free} (minimum {min})", { free: formatBytes(data.storage_free_bytes), min: formatBytes(data.storage_min_free_bytes) });
    if (data.storage_status === "low") text += " – " + t("low storage!");
    if (typeof data.storage_hours_left === "number") {
      const days = data.storage_hours_left / 24;
      text += "; " + t("at the current rate it reaches the minimum in {time}", { time: days >= 2 ? t("about {n} days", { n: Math.floor(days) }) : t("about {n} hours", { n: Math.floor(data.storage_hours_left) }) });
      if (data.storage_status === "warning") text += " – " + t("warning!");
    }
    text += ".";
  }
  const stale = (data.stations || []).filter((station) => station.state === "stale");
  if (data.recording_status === "degraded") text += " " + t("Warning: no new finalized segment: {stations}.", { stations: stale.map((station) => station.name).join(", ") });
  else if (data.recording_status === "starting") text += " " + t("Recording is starting; no new finalized segment yet.");
  else if (data.recording_status === "ok") text += " " + t("Recording is producing new segments.");
  else if (data.recording_status === "unknown") text += " " + t("Recording progress cannot be checked.");
  if ($("health").textContent !== text) $("health").textContent = text;
}

async function loadDaily() {
  const data = await request("/api/daily-archive");
  dailyRules = data.rules;
  dailyConfigured = data.archive_configured;
  $("daily-state").textContent = t(data.archive_configured
    ? "A day is archived {hours} hours after it ends (UTC). Archive.org uploads are available."
    : "A day is archived {hours} hours after it ends (UTC). Archive.org is not configured, so days are kept locally only.", { hours: data.grace_hours });
  $("daily-upload").disabled = !data.archive_configured;
  updateOptions($("daily-station"), Array.from($("station-select").options).map((option) => [option.value, option.textContent]));
  if (!$("daily-form").contains(document.activeElement)) fillDailyForm();
  const rows = $("daily-rows");
  if (rows.contains(document.activeElement)) return;
  rows.replaceChildren();
  for (const day of data.days) {
    const row = document.createElement("tr");
    cell(row, day.day);
    cell(row, day.station);
    const recorded = new Date(day.recorded_seconds * 1000).toISOString().slice(11, 19);
    cell(row, day.gap_count ? t("{recorded}, {gaps} gaps", { recorded, gaps: day.gap_count }) : recorded);
    cell(row, day.error ? `${t(day.status)}: ${t(day.error)}` : t(day.status));
    const actions = cell(row, "");
    for (const file of day.files) {
      if (file.status === "removed") continue;
      const link = document.createElement("a");
      link.href = `/api/daily-archive/files/${encodeURIComponent(file.id)}/download`;
      link.textContent = file.kind === "audio" ? t("Audio") : t("Notes");
      actions.append(link, " ");
    }
    if (day.item_id && day.status === "verified") {
      const link = document.createElement("a");
      link.href = `https://archive.org/details/${encodeURIComponent(day.item_id)}`;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = "Archive.org";
      actions.append(link, " ");
    }
    if (["failed", "empty", "skipped"].includes(day.status)) {
      actions.append(button(t("Retry"), async () => {
        await request(`/api/daily-archive/days/${day.station_id}/${day.day}/retry`, "POST", {});
        await loadDaily();
      }));
    }
    if (["pending", "failed"].includes(day.status)) {
      actions.append(button(t("Skip"), async () => {
        await request(`/api/daily-archive/days/${day.station_id}/${day.day}/skip`, "POST", {});
        await loadDaily();
      }));
    }
    rows.appendChild(row);
  }
}

function fillDailyForm() {
  const id = Number($("daily-station").value);
  const rule = dailyRules.find((item) => item.station_id === id);
  $("daily-enabled").checked = rule ? rule.enabled : false;
  $("daily-format").value = rule ? rule.format : "auto";
  $("daily-first").value = rule ? rule.first_day : new Date().toISOString().slice(0, 10);
  $("daily-upload").checked = rule ? rule.upload : false;
  $("daily-prefix").value = rule ? rule.item_prefix : "";
  $("daily-delete").checked = rule ? rule.delete_after_verify : false;
  $("daily-delete-recordings").checked = rule ? rule.delete_recordings : false;
  $("daily-rights").checked = false;
  $("daily-upload-fields").hidden = !$("daily-upload").checked;
}

$("daily-station").addEventListener("change", fillDailyForm);
$("daily-upload").addEventListener("change", () => { $("daily-upload-fields").hidden = !$("daily-upload").checked; });
$("daily-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const upload = $("daily-upload").checked;
    if (upload && !confirm(t("Every archived day of this station will be uploaded to Archive.org and become public. Continue?"))) return;
    await request("/api/daily-archive/rules", "POST", {
      station_id: Number($("daily-station").value), enabled: $("daily-enabled").checked, upload,
      item_prefix: $("daily-prefix").value, format: $("daily-format").value, first_day: $("daily-first").value,
      delete_after_verify: upload && $("daily-delete").checked, delete_recordings: upload && $("daily-delete-recordings").checked,
      rights_confirmed: upload && $("daily-rights").checked
    });
    notice(t("Daily archive settings saved."));
    await loadDaily();
  } catch (err) { notice(err.message); }
});

async function refresh() {
  if (!authenticated || polling) return;
  polling = true;
  try { await Promise.all([loadStations(), loadClips(), loadPublishing(), loadHealth(), loadTranscripts()]); await loadDaily(); if ($("capacity-details").open) await loadCapacity(); }
  catch (err) { notice(err.message); }
  finally { polling = false; }
}

async function applyStationLink() {
  const station = new URLSearchParams(location.search).get("station");
  if (station && /^[1-9][0-9]*$/.test(station) &&
      Array.from($("station-select").options).some((option) => option.value === station)) {
    $("station-select").value = station;
    await loadTimeline();
  }
}

$("login-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const data = await request("/api/auth/login", "POST", { identifier: $("identifier").value, password: $("password").value });
    $("password").value = "";
    $("identity").textContent = t("Logged in: {identifier}", { identifier: data.user.identifier });
  showSettingsFor(data.user);
    $("login-section").hidden = true;
    $("app").hidden = false;
    authenticated = true;
    notice("");
    await refresh();
    await applyStationLink();
  } catch (err) { notice(err.message); }
});

$("logout").addEventListener("click", async () => {
  try { await request("/api/auth/logout", "POST", {}); showLogin(); notice(t("Logged out.")); }
  catch (err) { notice(err.message); }
});

$("credentials-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    await request("/api/auth/credentials", "POST", { current_password: $("current-password").value,
      new_identifier: $("new-identifier").value, new_password: $("new-password").value });
    event.currentTarget.reset();
    showLogin();
    notice(t("Login details changed; log in again."));
  } catch (err) { notice(err.message); }
});

// ---- Stream finder ----
// finderState keeps the last request and everything it found, so "Check
// more" can continue it. finderHint is the page scanned last for the station
// being edited, sent with name searches for that station only; the server
// uses it only when the search is about that site.
const finderState = { body: null, candidates: [], result: null, busy: false };
let finderHint = null;

// finderStationKey identifies the station in the form ("" for a new one).
function finderStationKey() {
  return $("station-form").dataset.edit || "";
}

// Where a candidate address came from, as the server names it.
function finderSource(found) {
  switch (found) {
    case "audio tag": return t("audio tag");
    case "source tag": return t("source tag");
    case "video tag": return t("video tag");
    case "player setting": return t("player setting");
    case "player script": return t("player script");
    case "embedded player": return t("embedded player");
    case "link": return t("link");
    case "page text": return t("page text");
    case "playlist": return t("playlist");
    case "given address": return t("given address");
    case "mount in a status address": return t("mount in a status address");
    case "player page": return t("player page");
    case "site script": return t("site script");
    case "status data": return t("status data");
    default: return found || "";
  }
}

// hlsCodecName names the audio codec of an HLS CODECS attribute.
function hlsCodecName(codecs) {
  const first = (codecs || "").split(",")[0].trim().toLowerCase();
  return { "mp4a.40.2": "AAC", "mp4a.40.5": "HE-AAC", "mp4a.40.29": "HE-AACv2", "mp4a.40.34": "MP3", "mp4a.6b": "MP3", "opus": "Opus", "flac": "FLAC", "ac-3": "AC-3", "ec-3": "E-AC-3" }[first] || first.toUpperCase();
}

function finderCodec(c) {
  if (c.kind === "hls") return hlsCodecName(c.codec);
  return c.codec ? codecName(c.codec, c.profile) : "";
}

function finderKbit(rate) {
  return `${Math.round(rate / 1000)} kbit/s`;
}

// describeCandidate lists format, quality and origin of one candidate.
function describeCandidate(c) {
  const parts = [];
  parts.push(t({ audio: "audio stream", hls: "HLS", playlist: "playlist", page: "web page" }[c.kind] || "unknown"));
  let codec = finderCodec(c);
  if (codec && c.container === "ogg") codec = t("{codec} in Ogg", { codec });
  if (codec) parts.push(codec);
  if (/^flac$/i.test(c.codec || "")) parts.push(t("lossless"));
  const rate = c.bit_rate || c.directory_bit_rate;
  if (rate) parts.push(finderKbit(rate) + (c.bit_rate ? "" : " " + t("(per directory)")));
  else if (c.verified) parts.push(t("bit rate unknown"));
  if (c.kind === "hls" && c.variants && c.variants.length > 1) {
    parts.push(t("{n} variants: {rates}", { n: c.variants.length, rates: c.variants.map((v) => v.bit_rate ? Math.round(v.bit_rate / 1000) : "?").join(" / ") + " kbit/s" }));
  }
  if (c.channels) parts.push(c.channels === 1 ? t("mono") : c.channels === 2 ? t("stereo") : t("{n} channels", { n: c.channels }));
  if (c.sample_rate) parts.push(`${c.sample_rate / 1000} kHz`);
  if (c.directory_codec && c.codec && c.kind !== "hls" && c.directory_codec.toLowerCase() !== c.codec.toLowerCase()) {
    parts.push(t("the directory says {codec}", { codec: c.directory_codec }));
  }
  if (c.verified) parts.push(c.live ? t("live, verified") : t("verified"));
  parts.push(t("found in: {where}", { where: finderSource(c.found) }));
  return parts.join(" · ");
}

// finderTitles says whether track titles can be read from the stream.
function finderTitles(c) {
  const sample = c.metadata_sample ? ` “${c.metadata_sample}”` : "";
  switch (c.metadata) {
    case "icy": return t("Track titles: yes") + sample;
    case "icy-empty": return t("Track titles: sent, but empty");
    case "icy-station": return t("Track titles: only the station name or address") + sample;
    case "icy-unknown": return t("Track titles: announced, none seen during the check");
    case "ogg": return t("Track titles in Ogg comments; OASA records ICY titles only") + sample;
    case "hls-daterange": return t("Track titles in the HLS playlist; OASA records ICY titles only");
    case "hls-id3": return t("Track titles in HLS ID3 tags; OASA records ICY titles only");
    case "none": return t("Track titles: none");
    default: return "";
  }
}

function finderStream(c) {
  return c.verified && (c.kind === "audio" || c.kind === "hls");
}

function finderHost(raw) {
  try { return new URL(raw).hostname; } catch { return raw; }
}

function finderVariant(c, groupName) {
  const item = document.createElement("li");
  const head = document.createElement("strong");
  const rate = c.bit_rate || c.directory_bit_rate;
  head.textContent = [finderCodec(c), rate ? finderKbit(rate) : ""].filter(Boolean).join(" ") || t("stream");
  const address = document.createElement("code");
  address.textContent = c.url;
  const details = document.createElement("small");
  details.textContent = describeCandidate(c) + (c.problem ? ` · ${t(c.problem)}` : "");
  item.append(head, " ", address, details);
  const titles = finderTitles(c);
  if (titles) {
    const line = document.createElement("small");
    line.className = c.metadata === "icy" ? "finder-titles ok" : "finder-titles";
    line.textContent = titles;
    item.appendChild(line);
  }
  if (c.alternates && c.alternates.length) {
    const line = document.createElement("small");
    line.textContent = t("Also reachable as: {list}", { list: c.alternates.join(", ") });
    item.appendChild(line);
  }
  item.appendChild(button(t("Use"), () => {
    const form = $("station-form");
    form.elements.stream_url.value = c.url;
    // Only a real station name is filled in, never an address fragment.
    if (!form.elements.name.value && groupName) form.elements.name.value = groupName;
    notice(t("Stream address filled in; save the station."));
    form.elements.stream_url.focus();
  }));
  if (!$("extra-stream").hidden) {
    item.appendChild(button(t("Add as extra stream"), () => {
      $("extra-url").value = c.url;
      $("extra-label").value = [finderCodec(c), rate ? `${Math.round(rate / 1000)}k` : ""].filter(Boolean).join(" ").slice(0, 40) || "extra";
      $("extra-label").focus();
    }));
  }
  return item;
}

function finderOther(c) {
  const item = document.createElement("li");
  const title = document.createElement("strong");
  title.textContent = c.name || c.label || finderHost(c.url);
  const address = document.createElement("code");
  address.textContent = c.url;
  const details = document.createElement("small");
  details.textContent = c.kind === "metadata"
    ? t("Now-playing or station data (not audio)") + " · " + t("found in: {where}", { where: finderSource(c.found) })
    : describeCandidate(c) + (c.problem ? ` · ${t(c.problem)}` : "");
  item.append(title, " ", address, details);
  return item;
}

// renderFinder shows working streams grouped by channel, with the bit rate
// variants of a channel side by side, and everything else folded away.
function renderFinder() {
  const data = finderState.result;
  const box = $("finder-results");
  box.replaceChildren();
  for (const text of data.notes || []) {
    const p = document.createElement("p");
    p.textContent = t(text);
    box.appendChild(p);
  }
  if (data.query) {
    const p = document.createElement("p");
    p.textContent = t("Searched the directories for: {name}", { name: data.query });
    box.appendChild(p);
  }
  if (data.hint) {
    const p = document.createElement("p");
    p.textContent = t("Hits related to {site} are ranked first.", { site: data.hint });
    box.appendChild(p);
  }
  const streams = finderState.candidates.filter(finderStream);
  const others = finderState.candidates.filter((c) => !finderStream(c));
  if (!finderState.candidates.length) {
    const p = document.createElement("p");
    p.textContent = t("No results.");
    box.appendChild(p);
  }
  // Stations of different countries may share a name: group by both.
  const groups = new Map();
  for (const c of streams) {
    const name = c.group || c.name || c.label || finderHost(c.url);
    const key = `${name}\u0000${c.country || ""}`;
    if (!groups.has(key)) groups.set(key, { name, members: [] });
    groups.get(key).members.push(c);
  }
  const list = document.createElement("ul");
  list.className = "finder-list";
  if (groups.size > 4) {
    const filter = document.createElement("input");
    filter.type = "search";
    filter.className = "finder-filter";
    filter.placeholder = t("Filter the results");
    filter.setAttribute("aria-label", t("Filter the results"));
    filter.addEventListener("input", () => {
      const query = filter.value.trim().toLowerCase();
      for (const item of list.children) item.hidden = Boolean(query) && !item.dataset.search.includes(query);
    });
    const count = document.createElement("small");
    count.textContent = t("{n} channels or stations found", { n: groups.size });
    box.append(filter, count);
  }
  for (const { name, members } of groups.values()) {
    members.sort((a, b) => (b.bit_rate || b.directory_bit_rate || 0) - (a.bit_rate || a.directory_bit_rate || 0));
    const item = document.createElement("li");
    item.className = "finder-group";
    item.dataset.search = [name, ...members.map((c) => `${c.name || ""} ${c.url} ${c.country || ""}`)].join(" ").toLowerCase();
    const title = document.createElement("strong");
    title.textContent = name;
    item.appendChild(title);
    const facts = [];
    const country = members.find((c) => c.country);
    if (country) facts.push(country.country);
    if (members.some((c) => c.same_site)) facts.push(t("served from the station's own domain"));
    if (members.length > 1) facts.push(t("{n} variants", { n: members.length }));
    if (facts.length) item.append(" ", facts.join(" · "));
    const homepage = members.find((c) => c.homepage);
    if (homepage) {
      const link = document.createElement("a");
      link.href = homepage.homepage;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = t("Station page");
      item.append(" ", link);
    }
    const variants = document.createElement("ul");
    variants.className = "finder-variants";
    // The group name fills the station name only when it comes from a
    // station name, not from an address.
    const stationName = members.some((c) => c.name) ? name : "";
    for (const c of members) variants.appendChild(finderVariant(c, stationName));
    item.appendChild(variants);
    list.appendChild(item);
  }
  box.appendChild(list);
  if (data.unchecked) {
    box.appendChild(finderButton(t("Check {n} more addresses", { n: data.unchecked }), () => runFinder("more")));
  }
  if (others.length) {
    const details = document.createElement("details");
    const summary = document.createElement("summary");
    summary.textContent = t("{n} other addresses (not audio, or not working)", { n: others.length });
    const rest = document.createElement("ul");
    rest.className = "finder-list";
    for (const c of others) rest.appendChild(finderOther(c));
    details.append(summary, rest);
    box.appendChild(details);
  }
  if (finderState.body && finderState.body.page_url && !streams.length) {
    box.appendChild(finderButton(t("Search the directories for this site"), () => {
      let site = finderState.body.page_url;
      try { site = new URL(site).origin + "/"; } catch { /* keep the address as typed */ }
      $("finder-input").value = site;
      return runFinder("search");
    }));
  }
  if (data.links && data.links.length) {
    const p = document.createElement("p");
    p.textContent = t("Manual search in your browser:") + " ";
    data.links.forEach((entry, index) => {
      const link = document.createElement("a");
      link.href = entry.url;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = t(entry.name);
      if (index) p.append(" · ");
      p.appendChild(link);
    });
    box.appendChild(p);
  }
}

// finderButton is a button of the finder results; like the search buttons,
// it is disabled while a finder request runs.
function finderButton(label, action) {
  const b = button(label, action);
  b.classList.add("finder-action");
  b.disabled = finderState.busy;
  return b;
}

function setFinderBusy(busy) {
  finderState.busy = busy;
  for (const b of [$("finder-page"), $("finder-search"), ...document.querySelectorAll("#finder-results .finder-action")]) b.disabled = busy;
}

const finderNoStreamNote = "No working stream address was found on the page or on the player pages it links to. Addresses that the page loads later with JavaScript cannot be seen; try the directories.";

function showFinderResult(data, append) {
  if (!append) finderState.candidates = [];
  const seen = new Set(finderState.candidates.map((c) => c.url));
  for (const c of data.candidates || []) {
    if (!seen.has(c.url)) { seen.add(c.url); finderState.candidates.push(c); }
  }
  // A later batch keeps the notes of the earlier ones; the "nothing found"
  // note goes once any batch found a working stream.
  if (append && finderState.result) {
    const notes = [...(finderState.result.notes || [])];
    for (const note of data.notes || []) if (!notes.includes(note)) notes.push(note);
    data = { ...finderState.result, ...data, notes };
  }
  if (finderState.candidates.some(finderStream)) data = { ...data, notes: (data.notes || []).filter((note) => note !== finderNoStreamNote) };
  finderState.result = data;
  renderFinder();
}

// A custom User-Agent is at most 256 printable ASCII characters; the server
// checks it again.
function validUserAgent(value) {
  return /^[ -~]{0,256}$/.test(value);
}

async function runFinder(mode) {
  if (finderState.busy) return;
  const more = mode === "more";
  let body;
  if (more) {
    if (!finderState.body || !finderState.result) return;
    body = { ...finderState.body, offset: finderState.result.next_offset };
  } else {
    const value = $("finder-input").value.trim();
    if (!value) throw new Error(t("Enter a web page or station name."));
    const asPage = mode === "page" || (mode === "auto" && /^https?:\/\//i.test(value));
    if (!validUserAgent($("station-user-agent").value.trim())) throw new Error(t("The User-Agent may contain only printable ASCII characters, at most 256."));
    if (asPage && !/^https?:\/\//i.test(value)) throw new Error(t("The web page address must start with http:// or https://."));
    // The form's User-Agent is used for the page and the candidate streams,
    // never for the directory services.
    const ua = $("station-user-agent").value.trim();
    body = asPage ? { page_url: value } : { query: value };
    if (!asPage && finderHint && finderHint.station === finderStationKey()) body.hint_url = finderHint.page;
    if (ua) body.user_agent = ua;
  }
  setFinderBusy(true);
  const status = document.createElement("p");
  status.textContent = t("Searching; this can take up to half a minute…");
  if (more) $("finder-results").appendChild(status);
  else $("finder-results").replaceChildren(status);
  try {
    const data = await request("/api/stream-finder", "POST", body);
    if (!more) finderState.body = body;
    // Only a page that was scanned successfully becomes the hint.
    if (body.page_url && !more) finderHint = { page: body.page_url, station: finderStationKey() };
    setFinderBusy(false);
    showFinderResult(data, more);
  } catch (err) {
    status.remove();
    throw err;
  } finally {
    setFinderBusy(false);
  }
}

$("finder-page").addEventListener("click", () => runFinder("page").catch((err) => notice(err.message)));
$("finder-search").addEventListener("click", () => runFinder("search").catch((err) => notice(err.message)));
$("finder-input").addEventListener("keydown", (event) => {
  if (event.key !== "Enter") return;
  event.preventDefault();
  runFinder("auto").catch((err) => notice(err.message));
});

$("station-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  const data = new FormData(form);
  try {
    const editing = form.dataset.edit;
    const userAgent = String(data.get("user_agent") || "").trim();
    if (!validUserAgent(userAgent)) throw new Error(t("The User-Agent may contain only printable ASCII characters, at most 256."));
    const retention = data.has("retention_enabled");
    if (retention && !form.dataset.retentionWas &&
        !confirm(t("Recordings older than {days} days can be deleted if the operator has enabled deletion. Deletion cannot be undone. Continue?", { days: data.get("retention_days") }))) return;
    const lat = String(data.get("latitude") || "").trim();
    const lon = String(data.get("longitude") || "").trim();
    if ((lat === "") !== (lon === "")) throw new Error(t("Enter both coordinates or neither."));
    const country = String(data.get("country") || "").trim().toUpperCase();
    if (country && !/^[A-Z]{2}$/.test(country)) throw new Error(t("The country must be a two-letter ISO code, such as HU."));
    const location = { name: String(data.get("location") || "").trim(), country,
      lat: lat === "" ? null : Number(lat), lon: lon === "" ? null : Number(lon) };
    await request(editing ? `/api/stations/${editing}/settings` : "/api/stations", "POST", {
      name: data.get("name"), slug: data.get("slug"), stream_url: data.get("stream_url"), description: data.get("description"),
      mode: data.get("mode"), transcode_codec: data.get("transcode_codec"), bitrate: data.get("bitrate"),
      segment_minutes: Number(data.get("segment_minutes")), retention_days: Number(data.get("retention_days")),
      auto_start: data.has("auto_start"), retention_enabled: retention, user_agent: userAgent,
      timezone: canonicalZone(data.get("timezone")), location
    });
    resetStationForm();
    notice(editing ? t("Station saved; the change takes effect at the next start.") : t("Station saved; recording can be started separately."));
    await loadStations();
  } catch (err) { notice(err.message); }
});


// ---- Settings (admins) ----
function showSettingsFor(user) {
  const admin = user && user.role === "admin";
  $("settings-section").hidden = !admin;
  if (admin) loadSettings().catch(() => {});
}

let settingsData = null;

function settingSourceText(item) {
  if (item.bootstrap || item.locked) return t("environment only");
  return { web: t("saved here"), environment: t("from environment"), default: t("default") }[item.source] || item.source;
}

function settingInput(item) {
  const id = `setting-${item.key}`;
  let input;
  if (item.kind === "bool") {
    input = document.createElement("select");
    for (const [value, label] of [["true", t("on")], ["false", t("off")]]) {
      const option = document.createElement("option");
      option.value = value;
      option.textContent = label;
      input.appendChild(option);
    }
    input.value = item.value === "true" ? "true" : "false";
  } else if (item.kind === "choice") {
    input = document.createElement("select");
    for (const choice of item.choices) {
      const option = document.createElement("option");
      option.value = choice;
      option.textContent = choice;
      input.appendChild(option);
    }
    input.value = item.value || item.default;
  } else {
    input = document.createElement("input");
    input.autocomplete = "off";
    if (item.kind === "secret") {
      input.type = "password";
      input.autocomplete = "new-password";
      input.placeholder = item.is_set ? t("set; type to replace") : t("not set");
      input.value = "";
    } else {
      input.value = item.value || "";
      if (item.default) input.placeholder = item.default;
    }
  }
  input.id = id;
  input.dataset.key = item.key;
  input.dataset.initial = input.value;
  if (item.bootstrap || item.locked) input.disabled = true;
  return input;
}

function renderSettings(data) {
  settingsData = data;
  const loadError = $("settings-load-error");
  loadError.hidden = !data.load_error;
  loadError.textContent = data.load_error ? t(data.load_error) : "";
  $("settings-pending").hidden = !data.restart_pending;
  $("settings-apply").disabled = !data.can_apply;
  const groups = $("settings-groups");
  if (groups.contains(document.activeElement)) return;
  groups.replaceChildren();
  let fieldset = null;
  let current = "";
  for (const item of data.settings) {
    if (item.group !== current) {
      current = item.group;
      fieldset = document.createElement("fieldset");
      fieldset.className = "settings-group";
      const legend = document.createElement("legend");
      legend.textContent = t(item.group);
      fieldset.appendChild(legend);
      if (item.group === "Telegram") {
        const panel = document.createElement("div");
        panel.id = "telegram-panel";
        fieldset.appendChild(panel);
      }
      groups.appendChild(fieldset);
    }
    const row = document.createElement("div");
    row.className = "setting";
    const label = document.createElement("label");
    label.htmlFor = `setting-${item.key}`;
    label.textContent = (item.sensitive ? "🔒 " : "") + t(item.label);
    const code = document.createElement("code");
    code.textContent = item.key;
    label.append(document.createElement("br"), code);
    const input = settingInput(item);
    const side = document.createElement("div");
    const source = document.createElement("span");
    source.className = "source";
    source.textContent = settingSourceText(item);
    side.appendChild(source);
    if (item.kind === "secret" && item.is_set && !item.bootstrap && !item.locked) {
      const clear = document.createElement("label");
      const box = document.createElement("input");
      box.type = "checkbox";
      box.dataset.clear = item.key;
      clear.append(box, " " + t("clear"));
      side.appendChild(clear);
    }
    if (item.source === "web" && !item.bootstrap && !item.locked) {
      side.appendChild(button(item.environment_set ? t("Use environment") : t("Use default"), () => saveSettings({ reset: [item.key] })));
    }
    row.append(label, input, side);
    if (item.help) {
      const help = document.createElement("small");
      help.textContent = t(item.help);
      row.appendChild(help);
    }
    fieldset.appendChild(row);
  }
  loadTelegramPanel().catch(() => {});
}

async function loadSettings() {
  renderSettings(await request("/api/settings"));
}

async function saveSettings(extra) {
  const values = {};
  for (const input of $("settings-groups").querySelectorAll("[data-key]")) {
    if (input.disabled) continue;
    if (input.value !== input.dataset.initial) values[input.dataset.key] = input.value;
  }
  for (const box of $("settings-groups").querySelectorAll("[data-clear]")) {
    if (box.checked) values[box.dataset.clear] = "";
  }
  const body = { values, reset: (extra && extra.reset) || [], password: $("settings-password").value };
  if (!Object.keys(values).length && !body.reset.length) throw new Error(t("Nothing was changed."));
  await request("/api/settings", "POST", body);
  $("settings-password").value = "";
  notice(t("Settings saved. Apply them to take effect."));
  await loadSettings();
}

async function applySettings() {
  if (!confirm(t("Applying restarts the worker: recordings pause for a few seconds and resume by themselves. Continue?"))) return;
  const listen = settingsData && settingsData.settings.find((item) => item.key === "OASA_LISTEN");
  await request("/api/settings/apply", "POST", {});
  notice(t("Applying the settings…"));
  for (let i = 0; i < 60; i++) {
    await new Promise((resolve) => setTimeout(resolve, 1000));
    try {
      await request("/api/auth/me");
      location.reload();
      return;
    } catch { /* still restarting, or the address changed */ }
  }
  notice(t("The worker did not answer here. If you changed the listen address, open it: {address}", { address: listen ? listen.value : "" }));
}

async function loadTelegramPanel() {
  const panel = $("telegram-panel");
  if (!panel) return;
  const data = await request("/api/telegram");
  panel.replaceChildren();
  const status = document.createElement("p");
  if (!data.configured) {
    status.textContent = t("The bot is off: set a bot token, allowed users and chats, then save and apply.");
    panel.appendChild(status);
    return;
  }
  const parts = [data.bot ? t("Bot: @{name}", { name: data.bot }) : t("Bot check failed: {error}", { error: data.bot_error || "" }),
    t("Mode: {mode}", { mode: data.mode })];
  if (data.webhook) {
    parts.push(data.webhook.url ? t("Registered webhook: {url}", { url: data.webhook.url }) : t("No webhook is registered."));
    if (data.webhook.pending_update_count) parts.push(t("{n} updates waiting", { n: data.webhook.pending_update_count }));
    if (data.webhook.last_error_message) parts.push(t("Last delivery error: {error}", { error: data.webhook.last_error_message }));
  }
  status.textContent = parts.join(" · ");
  panel.appendChild(status);
  if (data.mode === "webhook") {
    panel.appendChild(button(t("Register webhook: {url}", { url: data.webhook_url || "?" }), async () => {
      await request("/api/telegram/webhook", "POST", {});
      notice(t("Webhook registered."));
      await loadTelegramPanel();
    }));
  }
  if (data.alerts) {
    panel.appendChild(button(t("Send test message"), async () => {
      await request("/api/telegram/test", "POST", {});
      notice(t("Test message sent to the alert chats."));
    }));
  }
}

$("settings-form").addEventListener("submit", (event) => {
  event.preventDefault();
  saveSettings().catch((err) => notice(err.message));
});
$("settings-apply").addEventListener("click", () => applySettings().catch((err) => notice(err.message)));
$("settings-details").addEventListener("toggle", () => {
  if ($("settings-details").open) loadSettings().catch((err) => notice(err.message));
});

function resetStationForm() {
  const form = $("station-form");
  form.reset();
  finderHint = null;
  delete form.dataset.edit;
  delete form.dataset.retentionWas;
  form.elements.slug.readOnly = false;
  $("extra-stream").hidden = true;
  $("station-declared-note").hidden = true;
}

async function addExtraStream() {
  const parent = $("station-form").dataset.edit;
  if (!parent) throw new Error(t("Save the station first, then add extra streams while editing it."));
  const label = $("extra-label").value.trim();
  const url = $("extra-url").value.trim();
  if (!label || !/^https?:\/\//i.test(url)) throw new Error(t("Enter a label and an http:// or https:// stream address."));
  await request(`/api/stations/${parent}/streams`, "POST", { label, stream_url: url, profile: $("extra-profile").value });
  $("extra-label").value = "";
  $("extra-url").value = "";
  notice(t("Extra stream added; it records in parallel and starts and stops with the station."));
  await loadStations();
}

async function loadCapacity() {
  const data = await request("/api/capacity");
  const limits = data.limits;
  const parts = [t("{running} recorders running", { running: data.running }) +
    (limits.max_recorders ? " " + t("(limit {limit})", { limit: limits.max_recorders }) : "") + "."];
  if (data.cpu_percent_of_all_cores >= 0) {
    parts.push(t("Recorders use {cpu}% of all {cores} CPU cores", { cpu: data.cpu_percent_of_all_cores.toFixed(1), cores: data.cores }) +
      (limits.max_cpu_percent ? " " + t("(no new recorder starts above {limit}%)", { limit: limits.max_cpu_percent }) : "") + ".");
  }
  parts.push(t("Incoming {input} kbit/s, written {output} kbit/s", { input: data.input_kbps, output: data.output_kbps }) +
    (limits.max_input_kbps ? " " + t("(incoming limit {limit} kbit/s)", { limit: limits.max_input_kbps }) : "") + ".");
  if (data.opus_speed) parts.push(t("This machine encodes Opus at the best level {speed}x faster than real time per core.", { speed: Math.round(data.opus_speed) }));
  $("capacity-summary").textContent = parts.join(" ");
  const rows = $("capacity-rows");
  rows.replaceChildren();
  for (const recorder of data.recorders) {
    const row = document.createElement("tr");
    cell(row, recorder.name);
    cell(row, t(recorder.state));
    cell(row, recorder.decision === "copy" ? t("bit-identical copy") : recorder.decision || "–");
    cell(row, recorder.cpu_percent >= 0 ? `${recorder.cpu_percent.toFixed(1)}%` : "–");
    cell(row, recorder.input_kbps ? `${recorder.input_kbps} kbit/s` : "–");
    cell(row, recorder.output_kbps ? `${recorder.output_kbps} kbit/s` : "–");
    rows.appendChild(row);
  }
}
$("capacity-details").addEventListener("toggle", () => {
  if ($("capacity-details").open) loadCapacity().catch((err) => notice(err.message));
});
$("extra-add").addEventListener("click", () => addExtraStream().catch((err) => notice(err.message)));
$("station-cancel").addEventListener("click", resetStationForm);
$("load-retention").addEventListener("click", () => loadRetention().catch((err) => notice(err.message)));
$("retention-details").addEventListener("toggle", () => {
  if ($("retention-details").open) loadRetention().catch((err) => notice(err.message));
});

$("load-timeline").addEventListener("click", () => { loadTimeline().catch((err) => notice(err.message)); });
$("station-select").addEventListener("change", () => {
  lastTimeline = null;
  syncInputZone();
  playGeneration++;
  playback = null;
  updateOptions($("publish-segment"), []);
  $("audio").pause();
  $("playing-track").textContent = t("The title of the programme being played is unknown.");
  $("track-rows").replaceChildren();
  $("segment-rows").replaceChildren();
  $("tracks-txt").removeAttribute("href");
  $("tracks-csv").removeAttribute("href");
  $("timeline-summary").textContent = "";
});
$("play").addEventListener("click", () => {
  try { playAt(zoneISO($("play-time").value, inputZone)).catch((err) => notice(err.message)); }
  catch (err) { notice(err.message); }
});
$("audio").addEventListener("timeupdate", updatePlayingTrack);
$("audio").addEventListener("error", () => { if (playback) notice(t("The audio segment cannot be played.")); });
$("audio").addEventListener("ended", () => {
  if (playback) playAt(playback.end).catch(() => notice(t("The archive ends here or has a gap.")));
});

$("clip-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const start = zoneISO($("clip-start").value, inputZone);
    const end = zoneISO($("clip-end").value, inputZone);
    if (Date.parse(end) <= Date.parse(start)) throw new Error(t("The end must be later than the start."));
    await request("/api/exports/slice", "POST", { station_id: Number($("station-select").value), start_time: start,
      end_time: end, title: $("clip-title").value, format: $("clip-format").value });
    notice(t("The clip has been queued for processing."));
    await loadClips();
  } catch (err) { notice(err.message); }
});

$("transcript-engine").addEventListener("change", () => loadTranscripts().catch((err) => notice(err.message)));

$("transcript-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const start = zoneISO($("transcript-start").value, inputZone);
    const end = zoneISO($("transcript-end").value, inputZone);
    if (Date.parse(end) <= Date.parse(start)) throw new Error(t("The end must be later than the start."));
    const engine = $("transcript-engine").value;
    const external = !$("transcript-warning").hidden;
    if (external && !confirm(t("The selected audio will be sent to the external provider. Continue?"))) return;
    await request("/api/transcripts", "POST", { station_id: Number($("station-select").value), start_time: start,
      end_time: end, language: $("transcript-language").value, engine });
    notice(t("The transcript has been queued for processing."));
    await loadTranscripts();
  } catch (err) { notice(err.message); }
});

$("publish-type").addEventListener("change", () => {
  const segment = $("publish-type").value === "segment";
  $("publish-clip-field").hidden = segment;
  $("publish-segment-field").hidden = !segment;
});

$("publish-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const segment = $("publish-type").value === "segment";
    const selected = segment ? $("publish-segment").value : $("publish-clip").value;
    if (!selected) throw new Error(t("Choose audio to publish."));
    const path = segment ? `/api/segments/${encodeURIComponent(selected)}/publish` : `/api/exports/${encodeURIComponent(selected)}/publish`;
    await request(path, "POST", {
      item_id: $("publish-item").value, title: $("publish-title").value,
      description: $("publish-description").value, rights_confirmed: $("publish-rights").checked
    });
    $("publish-rights").checked = false;
    notice(t("The public upload has been queued."));
    await loadPublishing();
  } catch (err) { notice(err.message); }
});

$("time-mode").value = timeMode;
$("time-mode").addEventListener("change", () => {
  timeMode = $("time-mode").value === "utc" ? "utc" : "station";
  try { localStorage.setItem("oasa-time-mode", timeMode); } catch { /* storage unavailable */ }
  syncInputZone();
  renderTimeline(lastTimeline);
  if (authenticated) loadTranscripts().catch((err) => notice(err.message));
});
$("station-timezone-browser").addEventListener("click", () => {
  try { $("station-timezone").value = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC"; } catch { $("station-timezone").value = "UTC"; }
});
$("station-details").addEventListener("toggle", () => {
  const list = $("timezone-list");
  if (!$("station-details").open || list.childElementCount) return;
  for (const zone of OasaTime.zones()) {
    const option = document.createElement("option");
    option.value = zone;
    list.appendChild(option);
  }
});
updateZoneHints();
$("day").value = new Date().toISOString().slice(0, 10);
loadLanguage().then(() => request("/api/auth/me")).then((data) => {
  authenticated = true;
  $("login-section").hidden = true;
  $("app").hidden = false;
  $("identity").textContent = t("Logged in: {identifier}", { identifier: data.user.identifier });
  showSettingsFor(data.user);
  return refresh().then(applyStationLink);
}).catch((err) => { if (err.message !== t("Login required")) notice(err.message); });
setInterval(refresh, 10000);
