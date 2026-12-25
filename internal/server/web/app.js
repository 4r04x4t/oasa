"use strict";

const $ = (id) => document.getElementById(id);
// currentUser is the logged-in user (from login or /api/auth/me).
let currentUser = null;
let authenticated = false;
let playback = null;
let playGeneration = 0;
let lastTrackSecond = -1;
let polling = false;
let dailyRules = [];
let dailyDays = [];
let stationList = [];
let healthData = null;
let dailyConfigured = false;
let dailyIndexes = false;
let destinationList = [];
// Times are shown and typed in the station's time zone ("station"), in UTC
// ("utc") or in the zone of this device ("browser"); the choice is remembered
// per browser.
const timeModes = ["station", "utc", "browser"];
let timeMode = "station";
try { if (timeModes.includes(localStorage.getItem("oasa-time-mode"))) timeMode = localStorage.getItem("oasa-time-mode"); } catch { /* storage unavailable */ }
let lastTimeline = null;
let clipOptions = null;
let inputZone = "UTC";
const warnedZones = new Set();

// Translations: English is the source text. Other languages are loaded as a
// dictionary keyed by the English text; keys containing {0}, {1}… also
// match server messages that embed values.
const language = (() => {
  let saved = null;
  try { saved = localStorage.getItem("oasa-language"); } catch { /* storage unavailable */ }
  const known = (code) => [...$("language").options].some((option) => option.value === code);
  return known(saved) ? saved : known(document.documentElement.lang) ? document.documentElement.lang : "en";
})();
// Numbers and dates follow the language; English shows them the British way.
const locale = language === "en" ? "en-GB" : language;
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

// ownLanguageName is a language's own name, as the language list shows it.
function ownLanguageName(code) {
  return [...$("language").options].find((option) => option.value === code)?.textContent;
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

// notice shows the answer to an action. While a dialog covers the page, it
// appears in the dialog.
function notice(text) {
  const inDialog = document.querySelector("dialog[open] .dialog-message");
  const box = inDialog || $("notice");
  if (box.textContent !== text) box.textContent = text;
  // What stays at the top of the page keeps clear of the message.
  document.documentElement.style.setProperty("--notice", `${$("notice").offsetHeight && $("notice").offsetHeight + 12}px`);
}

// A message belongs to the last action. Pressing a button starts a new one
// and clears it, so that an answer given twice is shown and announced again.
document.addEventListener("click", (event) => {
  if (event.target.closest("button")) notice("");
}, true);

function showLogin() {
  authenticated = false;
  stopLiveReload();
  if (timeline) timeline.clear();
  $("tl").hidden = true;
  $("app").hidden = true;
  closePages();
  $("login-section").hidden = false;
  $("audio").pause();
  playback = null;
  playGeneration++;
  forgetSettings();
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
    // A mistyped current password is a 401 too, but the session goes on.
    if (response.status === 401 && data.detail !== "Wrong current password") showLogin();
    const detail = data.detail ? t(data.detail) : t("Request failed ({status}).", { status: response.status });
    throw Object.assign(new Error(data.setting && !detail.includes(data.setting) ? `${data.setting}: ${detail}` : detail), { status: response.status, data });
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

// redrawRows empties a table body that is about to be drawn again and
// returns a function to call afterwards: it puts the focus back on the same
// control of the same row (data-key), or on the row when the control is
// gone, and keeps the choices made in the rows' lists. It returns null, and
// the rows have to stay, while one of their fields is in use or one of
// their buttons is pressed down.
function redrawRows(rows) {
  const active = rows.contains(document.activeElement) ? document.activeElement : null;
  if (rows.matches(":active") || (active && active.matches("input, select"))) return null;
  const keyOf = (element) => element.closest("tr").dataset.key;
  const nameOf = (control) => control.dataset.control || control.textContent;
  const named = (row, name) => Array.from(row.querySelectorAll("a, button")).filter((control) => nameOf(control) === name);
  const focus = active && { key: keyOf(active), name: nameOf(active), nth: named(active.closest("tr"), nameOf(active)).indexOf(active) };
  const chosen = new Map();
  for (const select of rows.querySelectorAll("select")) {
    if (select.value !== select.dataset.drawn) chosen.set(keyOf(select), select.value);
  }
  rows.replaceChildren();
  return () => {
    for (const select of rows.querySelectorAll("select")) {
      select.dataset.drawn = select.value;
      if (chosen.has(keyOf(select))) select.value = chosen.get(keyOf(select));
    }
    const row = focus && focus.key && Array.from(rows.children).find((other) => other.dataset.key === focus.key);
    if (!row) return;
    const control = named(row, focus.name)[focus.nth];
    if (control && !control.disabled) { control.focus({ preventScroll: true }); return; }
    row.tabIndex = -1;
    row.focus({ preventScroll: true });
  };
}

// The poll does not refill a form that is in use or has unsaved input.
// Choosing the station whose settings a form shows is not input, and a value
// that is typed back leaves nothing to save.
const stationChoices = ["daily-station", "usage-station"];
// What a form held when it was last entered without unsaved input.
const cleanForms = new WeakMap();
// formState is what the fields of a form hold; of a password only whether one
// is typed.
function formState(form) {
  return JSON.stringify([...form.elements].filter((field) => !stationChoices.includes(field.id)).map((field) =>
    field.type === "checkbox" || field.type === "radio" ? field.checked : field.type === "password" ? Boolean(field.value) : field.value));
}
for (const id of ["daily-form", "usage-form", "auto-form", "llm-auto-form"]) {
  const form = $(id);
  for (const type of ["focusin", "pointerdown"]) form.addEventListener(type, () => { if (!form.dataset.unsaved) cleanForms.set(form, formState(form)); });
  // A save changes what is stored, so the state from before it says nothing.
  form.addEventListener("submit", () => cleanForms.delete(form));
  for (const type of ["input", "change"]) {
    form.addEventListener(type, (event) => {
      if (stationChoices.includes(event.target.id)) return;
      if (formState(form) === cleanForms.get(form)) delete form.dataset.unsaved;
      else form.dataset.unsaved = "1";
    });
  }
}

function formInUse(form) {
  const active = form.contains(document.activeElement) ? document.activeElement : null;
  return form.dataset.unsaved === "1" || Boolean(active && active.matches("input, select"));
}

// ---- Time zones (helpers in time.js) ----

function zoneOf(stationId) {
  const station = stationList.find((item) => String(item.id) === String(stationId));
  return (station && station.timezone) || "UTC";
}

// displayZone is the zone times are shown and typed in: UTC in UTC mode or
// when the browser does not know the station's zone or its own.
function displayZone(stationZone) {
  if (timeMode === "browser") {
    const zone = new Intl.DateTimeFormat().resolvedOptions().timeZone;
    return OasaTime.supported(zone) ? zone : "UTC";
  }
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
  if (input.id === "clip-start" || input.id === "clip-end") showClipOnTimeline();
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

// ---- Visual timeline (timeline.js) ----

let timeline = null;
let liveReloadTimer = 0;

function initTimeline() {
  if (timeline || typeof OasaTimeline === "undefined") return;
  timeline = OasaTimeline.createTimeline($("tl"), {
    t, language,
    onPlay: (ms) => {
      setInstantInput($("play-time"), ms);
      playAt(new Date(ms).toISOString()).catch((err) => notice(err.message));
    },
    onSelect: fillRangeInputs,
    onNotice: notice,
  });
}

// fillRangeInputs copies a timeline selection into the clip times and the
// playback start, and into the transcript times when it fits their 4-hour
// limit (rounded to whole seconds, as those inputs require).
function fillRangeInputs(startMs, endMs, gaps) {
  setInstantInput($("clip-start"), startMs);
  setInstantInput($("clip-end"), endMs);
  setInstantInput($("play-time"), startMs);
  if (endMs - startMs <= 4 * 3600 * 1000) {
    const range = OasaTimeline.helpers.transcriptRange(startMs, endMs, gaps);
    setInstantInput($("transcript-start"), range.start);
    setInstantInput($("transcript-end"), range.end);
  } else {
    notice(t("The selection is longer than 4 hours; the transcript range was not changed."));
  }
}

// showClipOnTimeline draws the clip times on the timeline.
function showClipOnTimeline() {
  if (timeline) timeline.setSelection(readInstantInput($("clip-start")), readInstantInput($("clip-end")));
}

// timelineSelection is the current timeline selection ({start, end} in
// milliseconds) or null, for other parts of the page.
function timelineSelection() {
  return timeline ? timeline.getSelection() : null;
}

function stopLiveReload() {
  clearTimeout(liveReloadTimer);
  liveReloadTimer = 0;
}

// scheduleLiveReload reloads a timeline whose window reaches into the future
// every 60 seconds while the page is visible.
function scheduleLiveReload() {
  stopLiveReload();
  if (!timeline || !timeline.wantsLiveReload()) return;
  const station = $("station-select").value;
  liveReloadTimer = setTimeout(() => {
    liveReloadTimer = 0;
    if (!authenticated || $("station-select").value !== station) return;
    if (document.visibilityState !== "visible") { scheduleLiveReload(); return; }
    loadTimeline().catch((err) => { notice(err.message); scheduleLiveReload(); });
  }, 60000);
}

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

// decisionText shows a recorder's encoding decision. "copy" has its own
// wording; the other decisions are translated through the dictionary's
// "{0}" templates (for example "opus {0}k (efficient re-encode of {1})").
function decisionText(decision) {
  if (!decision) return "";
  // The format chosen in the station form, named as it is there.
  if (decision === "legacy flac") return t("FLAC (lossless)");
  const chosen = /^legacy (\w+) (\d+)k$/.exec(decision);
  if (chosen) return `${chosen[1] === "opus" ? "Opus" : codecName(chosen[1])} ${chosen[2]} kbit/s`;
  return decision === "copy" ? t("bit-identical copy") : t(decision);
}

function describeSource(source) {
  const parts = [codecName(source.codec, source.profile)];
  if (source.bit_rate) parts.push(`${Math.round(source.bit_rate / 1000)} kbit/s`);
  if (source.channels) parts.push(source.channels === 1 ? t("mono") : t("{n} channels", { n: source.channels }));
  if (source.sample_rate) parts.push(`${(source.sample_rate / 1000).toLocaleString(locale)} kHz`);
  const decision = decisionText(source.decision);
  return `${parts.join(", ")} → ${decision}`;
}

function formatBytes(bytes) {
  if (!bytes) return "0 MiB";
  return bytes >= 1073741824 ? `${(bytes / 1073741824).toFixed(1)} GiB` : `${(bytes / 1048576).toFixed(1)} MiB`;
}

// formatLength shows seconds as m:ss or h:mm:ss (no words, so no t()).
function formatLength(seconds) {
  const total = Math.max(0, Math.round(Number(seconds) || 0));
  const h = Math.floor(total / 3600), m = Math.floor((total % 3600) / 60), sec = total % 60;
  const pad = (n) => String(n).padStart(2, "0");
  return h ? `${h}:${pad(m)}:${pad(sec)}` : `${m}:${pad(sec)}`;
}

function formatFileSize(bytes) {
  if (!bytes) return "";
  return bytes < 1048576 ? `${Math.max(1, Math.round(bytes / 1024))} KiB` : formatBytes(bytes);
}

function formatKHz(rate) {
  return `${(rate / 1000).toLocaleString(locale)} kHz`;
}

function formatDay(value) {
  return value ? value.slice(0, 10) : "–";
}

async function loadRetention() {
  const data = await request("/api/retention");
  let mode = data.delete_enabled
    ? t("Retention can remove older local segments hourly only after verifying an offloaded copy. The remote copy and index remain.")
    : t("Preview only: the operator has not enabled deletion (OASA_RETENTION_DELETE), so nothing is deleted.");
  if (data.deleted_files) mode += " " + t("Historical whole-file deletions: {files} files, {bytes} freed.", { files: data.deleted_files, bytes: formatBytes(data.freed_bytes) });
  if (data.unverified_pending) mode += " " + t("Warning: {n} older interrupted deletions lack copy evidence. They are preserved for operator inspection; see the retention guide.", { n: data.unverified_pending });
  if (data.unverified_remote_pending) mode += " " + t("Warning: {n} older automatic remote deletions are held for operator inspection; see the retention guide.", { n: data.unverified_remote_pending });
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
    if (!station.enabled && station.candidates) notes.push(t("local copies could be removed if turned on"));
    if (station.awaiting_copy) notes.push(t("{n} segments, {bytes} awaiting verified offload", { n: station.awaiting_copy, bytes: formatBytes(station.awaiting_copy_bytes) }));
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

// uploadBadgeText is the station list's short form of where and how often
// a station uploads, e.g. "S3 + Archive.org · hourly"; "" for local only.
function uploadBadgeText(uploads) {
  if (!uploads || !uploads.where) return "";
  let text = uploads.where;
  if (uploads.frequency) text += " · " + t(uploads.frequency);
  if (uploads.clips) text += " · " + t("clips");
  return text;
}

// copiedUntil keeps "Copied" on a button for 2 s across list refreshes.
const copiedUntil = new Map();

// copyStreamButton copies the stream address; without the clipboard API
// (plain HTTP on another host) it shows a selected read-only field.
function copyStreamButton(station) {
  const label = () => (Date.now() < (copiedUntil.get(station.id) || 0) ? t("Copied") : t("Copy stream URL"));
  const el = document.createElement("button");
  el.type = "button";
  el.textContent = label();
  el.dataset.control = "copy";
  const left = (copiedUntil.get(station.id) || 0) - Date.now();
  if (left > 0) setTimeout(() => { el.textContent = label(); }, left + 100);
  el.setAttribute("aria-label", t("Copy the stream URL of {name}", { name: station.name }));
  el.addEventListener("click", async () => {
    try {
      if (!navigator.clipboard || !window.isSecureContext) throw new Error("no clipboard");
      await navigator.clipboard.writeText(station.stream_url);
      copiedUntil.set(station.id, Date.now() + 2000);
      el.textContent = label();
      setTimeout(() => { el.textContent = label(); }, 2100);
    } catch {
      let field = el.nextElementSibling;
      if (!field || !field.classList.contains("copy-fallback")) {
        field = document.createElement("input");
        field.readOnly = true;
        field.className = "copy-fallback";
        field.setAttribute("aria-label", t("Stream URL of {name}", { name: station.name }));
        el.after(field);
      }
      field.value = station.stream_url;
      field.focus();
      field.select();
      notice(t("Copy the selected address with Ctrl+C."));
    }
  });
  return el;
}

// stationDefaults are the values that the form of a new station starts with.
let stationDefaults = { segment_minutes: 30, retention_days: 30 };

async function loadStations() {
  const data = await request("/api/stations");
  stationList = data.stations;
  stationDefaults = data.defaults;
  const first = !$("station-select").options.length;
  updateOptions($("station-select"), data.stations.map((station) => [String(station.id), station.name]));
  // The Listen page begins with a station that records.
  const recording = first && data.stations.find((station) => savesAudio(station));
  if (recording) $("station-select").value = String(recording.id);
  // The search section (transcription.js) lists the stations too; its poll
  // runs alongside this one, so after a page load (for example a language
  // switch) it would show "All stations" alone until the next poll.
  if (typeof fillSearchStations === "function") fillSearchStations();
  syncInputZone();
  renderStations();
}

// timelineRun numbers the loads: only the last one is shown.
let timelineRun = 0;

async function loadTimeline() {
  const station = $("station-select").value;
  if (!station) throw new Error(t("Choose a station."));
  const run = ++timelineRun;
  const params = new URLSearchParams({ station_id: station });
  if ($("day").value) params.set("date", $("day").value);
  const data = await request(`/api/timeshift/timeline?${params}`);
  if ($("station-select").value !== station || run !== timelineRun) return;
  data.params = params.toString();
  lastTimeline = data;
  renderTimeline(data);
  scheduleLiveReload();
  transcriptPaneLoad(station, $("day").value).then(() => llmPaneLoad(station, $("day").value)).catch((err) => notice(err.message));
}

// renderTimeline draws a loaded timeline in the current display zone; it is
// called again without refetching when the zone or mode changes.
function renderTimeline(data) {
  if (!data) return;
  const zone = displayZone(data.station.timezone);
  const params = new URLSearchParams(data.params);
  const publishable = data.segments.filter((segment) => segment.publishable)
    .map((segment) => [String(segment.id), OasaTime.range(Date.parse(segment.start_time), Date.parse(segment.end_time), zone)]);
  updateOptions($("publish-segment"), publishable);
  updateOptions($("send-segment"), publishable);
  const txtParams = new URLSearchParams(params);
  txtParams.set("format", "txt");
  const csvParams = new URLSearchParams(params);
  csvParams.set("format", "csv");
  $("tracks-txt").href = `/api/timeshift/tracks/export?${txtParams}`;
  $("tracks-csv").href = `/api/timeshift/tracks/export?${csvParams}`;
  const jsonParams = new URLSearchParams(params);
  jsonParams.set("format", "json");
  $("tracks-json").href = `/api/timeshift/tracks/export?${jsonParams}`;
  // The title text file is per UTC day: the chosen day, else today.
  const titleDay = params.get("date") || new Date().toISOString().slice(0, 10);
  for (const format of ["tracklist", "timestamps"]) {
    const titleParams = new URLSearchParams({ date: titleDay, format });
    $(`titles-${format}`).href = `/api/stations/${encodeURIComponent(data.station.id)}/metadata-log?${titleParams}`;
  }
  let summary = t("{n} segments; {seconds} seconds.", { n: data.total_segments, seconds: Math.round(data.total_duration_sec) });
  if (data.remote_segments > 0) summary += " " + t("{n} segments are stored only at the offload destination; playing or exporting them downloads them first.", { n: data.remote_segments });
  $("timeline-summary").textContent = summary;
  $("listen-empty").hidden = data.segments.length > 0;
  const segmentRows = $("segment-rows");
  segmentRows.replaceChildren();
  let previousEnd = NaN;
  for (const segment of data.segments) {
    const start = new Date(segment.start_time);
    const end = new Date(segment.end_time);
    // A clip cannot cross a gap; 50 ms matches the server's join tolerance.
    if (Number.isFinite(previousEnd) && start.getTime() - previousEnd > 50) {
      const gap = document.createElement("tr");
      gap.className = "gap-row";
      const gapCell = cell(gap, t("No recording for {duration}", { duration: formatLength((start.getTime() - previousEnd) / 1000) }));
      gapCell.colSpan = 2;
      segmentRows.appendChild(gap);
    }
    if (!Number.isNaN(end.getTime()) && !(end.getTime() <= previousEnd)) previousEnd = end.getTime();
    const row = document.createElement("tr");
    const when = cell(row, Number.isNaN(end.getTime()) ? formatStamp(segment.start_time, zone) : shortRange(start.getTime(), end.getTime(), zone));
    when.title = `${segment.start_time} – ${segment.end_time}`;
    const stored = { local: "", remote: t("remote"), cached: t("downloaded") }[segment.stored] || "";
    when.appendChild(element("small", "", [formatLength(segment.duration_sec), (segment.format || "").toUpperCase(), formatFileSize(segment.size_bytes),
      segment.salvaged ? t("Salvaged") : "", stored, segment.offload === "failed" ? t("upload failed") : ""].filter(Boolean).join(" · ")));
    const actions = cell(row, "").appendChild(element("div", "acts"));
    if (!Number.isNaN(start.getTime()) && !Number.isNaN(end.getTime())) {
      const from = OasaTime.firstMs(segment.start_time);
      actions.append(button(t("Play"), () => playFrom(from)));
      if (isAdmin()) {
        actions.append(button(t("Upload"), () => openUploadDialog({ station: data.station.id, start: from, end: end.getTime(), segment: segment.publishable ? String(segment.id) : "" })));
      }
    }
    if (segment.download_url) {
      const link = document.createElement("a");
      link.href = segment.download_url;
      link.download = "";
      link.textContent = t("Download");
      actions.append(" ", link);
    }
    if (!Number.isNaN(end.getTime())) actions.appendChild(clipTimesMenu(OasaTime.firstMs(segment.start_time), end.getTime()));
    segmentRows.appendChild(row);
  }
  // Recorded files the recorder gave up indexing: the audio exists on disk
  // but cannot be played or exported from here.
  for (const item of data.unindexable || []) {
    const row = document.createElement("tr");
    row.className = "gap-row";
    const text = cell(row, t("{start} – {end}: recorded file {file} could not be indexed after {attempts} attempts: {reason}", {
      start: formatStamp(item.start_time, zone), end: formatStamp(item.end_time, zone), file: item.file, attempts: item.attempts, reason: item.reason }));
    text.colSpan = 2;
    segmentRows.appendChild(row);
  }
  const rows = $("track-rows");
  rows.replaceChildren();
  for (const track of data.tracks) {
    // "No title" entries only end the title before them; ignored titles
    // and flapping are kept in the database but not listed.
    if (track.no_title || track.ignored || track.flap) continue;
    const date = new Date(track.timestamp_epoch * 1000);
    const row = document.createElement("tr");
    const end = track.end_time ? Date.parse(track.end_time) : NaN;
    const stampText = Number.isNaN(date.getTime()) ? track.timestamp
      : shortRange(date.getTime(), Number.isFinite(end) ? end : date.getTime(), zone).slice(0, Number.isFinite(end) ? undefined : -11);
    const stampCell = cell(row, stampText);
    if (!Number.isNaN(date.getTime())) stampCell.title = date.toISOString() + (Number.isFinite(end) ? " – " + new Date(end).toISOString() : "");
    cell(row, track.raw_text || t("Unknown"));
    const actions = cell(row, "").appendChild(element("div", "acts"));
    if (!Number.isNaN(date.getTime())) actions.append(button(t("Play"), () => playFrom(date.getTime())), clipTimesMenu(date.getTime(), Number.isFinite(end) ? end : date.getTime()));
    rows.appendChild(row);
  }
  if (data.tracks_truncated) notice(t("The track list is limited to the first 1000 entries shown."));
  renderProgrammes(data, zone);
  updateZoneHints();
  if (timeline) {
    timeline.setTimeZone(zone);
    timeline.load(data);
    showClipOnTimeline();
  }
  $("tl").hidden = !data.window || !timeline;
}

// shortRange is a time range of the chosen day; another day is named.
function shortRange(start, end, zone) {
  const from = OasaTime.wall(start, zone), to = OasaTime.wall(end, zone);
  const day = (wall, other) => (wall.slice(0, 10) === other ? "" : `${wall.slice(5, 10)} `);
  return `${day(from, $("day").value)}${from.slice(11, 19)} – ${day(to, from.slice(0, 10))}${to.slice(11, 19)}`;
}

// clipTimesMenu puts the times of a listed file or title into the clip form.
function clipTimesMenu(start, end) {
  const menu = element("details", "menu");
  const summary = element("summary", "", "⋯");
  summary.setAttribute("aria-label", t("Use these times"));
  const box = element("div");
  const use = (text, id, ms) => box.appendChild(button(text, () => { setInstantInput($(id), ms); showClipOnTimeline(); menu.open = false; }));
  use(t("Start"), "clip-start", start);
  use(t("End"), "clip-end", end);
  box.insertBefore(element("p", "menu-info", t("Use as the start or end of a clip:")), box.firstChild);
  menu.append(summary, box);
  return menu;
}

// playFrom plays from a listed moment. As with a click on the timeline, a
// moment without audio plays from the next recording.
function playFrom(ms) {
  setInstantInput($("play-time"), ms);
  if (timeline && timeline.playFrom(ms)) return undefined;
  return playAt(new Date(ms).toISOString());
}

async function playAt(target) {
  const station = $("station-select").value;
  if (!station) throw new Error(t("Choose a station."));
  const generation = ++playGeneration;
  const params = new URLSearchParams({ station_id: station, target_time: target });
  const result = await request(`/api/timeshift/resolve?${params}`);
  if (generation !== playGeneration) return;
  playback = { station, start: OasaTime.firstMs(result.start_time), end: result.end_time, generation };
  lastTrackSecond = -1;
  const audio = $("audio");
  $("player").hidden = false;
  const playing = stationList.find((other) => String(other.id) === station);
  $("player-station").textContent = playing ? playing.name : "";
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
  showProgramme(result);
}

// The speed and the volume of the player are remembered per browser. Every
// playback loads a new source, which starts with the default speed.
const playerSpeeds = [0.75, 1, 1.25, 1.5, 2];
{
  const audio = $("audio");
  const read = (key) => { try { return JSON.parse(localStorage.getItem(key)); } catch { return null; } };
  const write = (key, value) => { try { localStorage.setItem(key, JSON.stringify(value)); } catch { /* storage unavailable */ } };
  const speeds = $("player-speed");
  for (const speed of playerSpeeds) speeds.add(new Option(`${speed.toLocaleString(locale)}×`, speed));
  const saved = read("oasa-player-speed");
  audio.defaultPlaybackRate = audio.playbackRate = playerSpeeds.includes(saved) ? saved : 1;
  speeds.value = audio.playbackRate;
  speeds.addEventListener("change", () => { audio.playbackRate = Number(speeds.value); });
  // The player's own menu changes the speed, too, and offers more of them.
  audio.addEventListener("ratechange", () => {
    speeds.value = audio.playbackRate;
    if (!playerSpeeds.includes(audio.playbackRate) || audio.playbackRate === audio.defaultPlaybackRate) return;
    audio.defaultPlaybackRate = audio.playbackRate;
    write("oasa-player-speed", audio.playbackRate);
  });
  const sound = read("oasa-player-volume");
  if (sound && sound.volume >= 0 && sound.volume <= 1) {
    audio.volume = sound.volume;
    audio.muted = sound.muted === true;
  }
  audio.addEventListener("volumechange", () => write("oasa-player-volume", { volume: audio.volume, muted: audio.muted }));
}

$("theme").value = theme;
$("theme").addEventListener("change", () => {
  setTheme($("theme").value);
  try { localStorage.setItem("oasa-theme", theme); } catch { /* storage unavailable */ }
});

async function updatePlayingTrack() {
  if (!playback || !Number.isFinite($("audio").currentTime)) return;
  if (timeline && playback.station === $("station-select").value) timeline.setPlayhead(playback.start + $("audio").currentTime * 1000);
  const second = Math.floor($("audio").currentTime);
  $("player-time").textContent = OasaTime.stamp(playback.start + $("audio").currentTime * 1000, displayZone(zoneOf(playback.station)));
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

// clipFormatLabel describes a clip's format, e.g. "MP3 128k Mono 22.05 kHz"
// or "Original (AAC)".
function clipFormatLabel(job) {
  if (job.format === "copy") {
    const ext = (job.extension || "").replace(/^\./, "").toUpperCase();
    return ext ? `${t("Original")} (${ext})` : t("Original");
  }
  const parts = [(job.format || "").toUpperCase()];
  if (job.bitrate) parts.push(job.bitrate);
  if (job.channels === "mono") parts.push(t("Mono"));
  if (job.channels === "stereo") parts.push(t("Stereo"));
  if (job.sample_rate) parts.push(formatKHz(job.sample_rate));
  return parts.filter(Boolean).join(" ");
}

async function loadClipOptions() {
  if (clipOptions) return;
  const data = await request("/api/exports/options");
  clipOptions = {};
  for (const format of data.formats || []) clipOptions[format.id] = format;
  // The default does not replace a format that was chosen before it came.
  for (const option of $("clip-format").options) option.defaultSelected = option.value === data.default_format;
  updateClipFields();
}

// updateClipFields shows the settings the chosen clip format offers.
function updateClipFields() {
  const format = $("clip-format").value;
  const info = clipOptions && clipOptions[format];
  const bitrates = info ? info.bitrates || [] : [];
  const rates = info ? info.sample_rates || [] : [];
  const bitrate = $("clip-bitrate");
  const before = bitrate.dataset.format === format ? bitrate.value : "";
  updateOptions(bitrate, bitrates.map((value) => [value, value]));
  if (bitrate.dataset.format !== format) {
    bitrate.dataset.format = format;
    if (info && info.default_bitrate) bitrate.value = info.default_bitrate;
  } else if (before) bitrate.value = before;
  $("clip-bitrate-field").hidden = bitrates.length === 0;
  updateOptions($("clip-sample-rate"), [["0", t("Keep")]].concat(rates.map((rate) => [String(rate), formatKHz(rate)])));
  $("clip-sample-rate-field").hidden = rates.length === 0;
  if (rates.length === 0) $("clip-sample-rate").value = "0";
  $("clip-channels-field").hidden = format === "copy";
  if (format === "copy") $("clip-channels").value = "keep";
  // MP3 at 24 kHz and below allows at most 160k; the server checks it too.
  const rate = Number($("clip-sample-rate").value);
  const limit = info && info.max_low_rate_bitrate ? parseInt(info.max_low_rate_bitrate, 10) : 0;
  for (const option of bitrate.options) {
    option.disabled = Boolean(limit && rate > 0 && rate <= 24000 && parseInt(option.value, 10) > limit);
  }
  if (bitrate.selectedOptions.length && bitrate.selectedOptions[0].disabled) bitrate.value = info.max_low_rate_bitrate;
  $("clip-format-hint").textContent = format === "copy"
    ? t("Cheapest: the recorded audio is cut at frame boundaries without re-encoding, so the clip may start or end a few hundredths of a second off. All selected recordings must have the same format.")
    : format === "flac" ? t("FLAC of a lossy stream is several times larger than the original and adds no quality.") : "";
}

// showShareLink shows a new share link in box, with a button that revokes it,
// and lists it.
function showShareLink(box, share) {
  const link = document.createElement("a");
  link.href = new URL(share.path, location.origin).href;
  link.textContent = link.href;
  box.dataset.share = share.id;
  box.replaceChildren(t("Shareable link:") + " ", link, " ", button(t("Revoke"), () => revokeShare(share.id)));
  loadShares().catch((err) => notice(err.message));
}

// loadShares lists the links that still work, also those made by the bot.
async function loadShares() {
  if (!isAdmin()) { $("share-links").hidden = true; return; }
  const data = await request("/api/shares");
  $("share-links").hidden = data.shares.length === 0;
  const rows = $("share-rows");
  const refocus = redrawRows(rows);
  if (!refocus) return;
  for (const share of data.shares) {
    const row = document.createElement("tr");
    row.dataset.key = share.id;
    cell(row, `${t(uploadKinds[share.kind] || share.kind)}: ${share.name}`);
    cell(row, uploadTime(share.created_at));
    cell(row, uploadTime(share.expires_at));
    cell(row, "").appendChild(button(t("Revoke"), () => revokeShare(share.id)));
    rows.appendChild(row);
  }
  refocus();
}

async function revokeShare(id) {
  if (!confirm(t("Revoke this share link? It stops working at once."))) return;
  await request(`/api/shares/${encodeURIComponent(id)}`, "DELETE");
  for (const box of [$("share-result"), $("daily-share-result")]) {
    if (box.dataset.share === id) box.replaceChildren();
  }
  notice(t("The share link was revoked."));
  await loadShares();
}

// clipPage is the shown page of the clip table, newest clips first.
let clipPage = 1;

// deletedClips are the clips deleted in this window; the list no longer names
// them.
const deletedClips = new Set();

// updateClipChoices offers the clips of the shown page for publishing and for a
// private copy. A chosen clip stays chosen when it is on another page. If it
// cannot be sent any more, no clip is chosen: a form must never send another
// clip than the one the user chose.
function updateClipChoices(jobs, available) {
  for (const id of ["publish-clip", "send-clip"]) {
    const select = $(id);
    const chosen = select.selectedOptions[0];
    const first = select.options.length === 0;
    const items = [...available];
    if (chosen && !deletedClips.has(chosen.value) && !jobs.some((job) => job.id === chosen.value)) items.push([chosen.value, chosen.textContent]);
    updateOptions(select, items);
    if (first || chosen && select.value === chosen.value) continue;
    select.selectedIndex = -1;
    if (chosen && id === "publish-clip") $("publish-rights").checked = false;
  }
}

async function loadClips(page = clipPage) {
  clipPage = page;
  const data = await request(`/api/exports?page=${page}`);
  if (page !== clipPage) return; // Another page was opened meanwhile.
  const pages = Math.max(1, Math.ceil(data.total / data.page_size));
  if (page > pages) return loadClips(pages);
  const before = (page - 1) * data.page_size;
  $("clip-pages").hidden = pages === 1;
  const shown = t("Clips {from}–{to} of {total}", { from: before + 1, to: before + data.jobs.length, total: data.total });
  if ($("clip-range").textContent !== shown) $("clip-range").textContent = shown;
  $("clip-newer").disabled = page === 1;
  $("clip-older").disabled = page === pages;
  const rows = $("clip-rows");
  const available = [];
  const refocus = redrawRows(rows);
  for (const job of data.jobs) {
    const row = document.createElement("tr");
    row.dataset.key = job.id;
    const label = clipFormatLabel(job);
    cell(row, job.title || job.output_filename || job.id);
    cell(row, label);
    cell(row, t(job.error_msg || job.status));
    const actions = cell(row, "");
    const moved = (job.copies || []).find((copy) => copy.local_state !== "kept");
    if (job.status === "completed" && job.stored_locally === false && moved) {
      const note = document.createElement("small");
      note.textContent = moved.destination === "ftp" ? t("Stored only at the FTP server") : t("Stored only at S3");
      actions.append(note, " ");
      if (moved.local_state === "removed" && moved.status === "verified" && currentUser && currentUser.role === "admin") {
        actions.append(button(t("Restore"), async () => {
          await request(`/api/destination-uploads/${encodeURIComponent(moved.id)}/restore`, "POST", {});
          notice(t("The clip will be restored from the copy."));
          await Promise.all([loadClips(), loadDestinations()]);
        }));
      } else if (moved.local_state === "restoring") {
        actions.append(t("Restoring…"));
      }
    } else if (job.status === "completed") {
      available.push([job.id, `${job.title || job.output_filename || job.id}${label ? ` (${label})` : ""}`]);
      const link = document.createElement("a");
      link.href = `/api/exports/${encodeURIComponent(job.id)}/download`;
      link.textContent = t("Download");
      actions.append(link, " ", button(t("Share ({hours} h)", { hours: data.share_link_hours }), async () => {
        const share = await request(`/api/exports/${encodeURIComponent(job.id)}/share`, "POST", {});
        showShareLink($("share-result"), share);
      }));
      if (isAdmin() && dailyConfigured) {
        actions.append(" ", button(t("Upload"), () => openUploadDialog({ station: job.station_id, start: Date.parse(job.start_time), end: Date.parse(job.end_time), clip: job.id, title: job.title || "" })));
      }
    }
    if (isAdmin() && job.status !== "deleting" && job.status !== "running") {
      actions.append(" ", button(t("Rename"), () => renameClip(job)));
      const remove = button(t("Delete"), () => deleteClip(job));
      remove.className = "danger";
      actions.append(remove);
    }
    if (refocus) rows.appendChild(row);
  }
  if (refocus) refocus();
  updateClipChoices(data.jobs, available);
}

async function loadTranscripts() {
  const data = await request("/api/transcripts");
  const engines = data.engines || [];
  const form = $("transcript-form");
  form.hidden = engines.length === 0;
  $("transcript-engines").textContent = engines.length === 0 ? t("Transcription is not configured.")
    : t("Available: {engines}.", { engines: engines.map((engine) => engine.external ? engineLabel(engine.name) : t("local (audio stays on this machine)")).join(", ") });
  const choices = engines.map((engine) => [engine.name, engineLabel(engine.name)]);
  if (data.auto_available) choices.unshift(["auto", engineLabel("auto")]);
  updateOptions($("transcript-engine"), choices);
  const chosen = $("transcript-engine").value;
  $("transcript-warning").hidden = !engines.some((engine) => engine.external && (engine.name === chosen || chosen === "auto"));
  const rows = $("transcript-rows");
  const refocus = redrawRows(rows);
  if (!refocus) return;
  for (const job of data.jobs) {
    const row = document.createElement("tr");
    row.dataset.key = job.id;
    const start = Date.parse(job.start_time);
    const end = Date.parse(job.end_time);
    cell(row, Number.isNaN(start) || Number.isNaN(end) ? `${job.start_time} – ${job.end_time}`
      : OasaTime.range(start, end, displayZone(zoneOf(job.station_id))));
    cell(row, engineLabel(job.engine) + (job.origin === "auto" ? ` (${t("automatic")})` : ""));
    let progress = job.status === "completed" ? t("done") : `${t(job.status)} (${job.chunks_done}/${job.chunks_total})`;
    if (job.status === "pending" && job.hold_reason === "daily_budget") progress += " – " + t("waiting for the daily Workers AI budget");
    if (job.status === "pending" && job.hold_reason === "rate_limited") progress += " – " + t("the provider is busy; retrying later");
    if (job.status === "pending" && job.hold_reason === "unavailable") progress += " – " + t("the engine is not available; retrying later");
    cell(row, job.error ? `${progress}: ${t(job.error)}` : progress);
    const actions = cell(row, "");
    if (job.status === "completed") {
      for (const format of ["txt", "text", "srt", "vtt", "json"]) {
        const link = document.createElement("a");
        link.href = `/api/transcripts/${encodeURIComponent(job.id)}/download?format=${format}`;
        link.textContent = format === "text" ? t("text only") : format.toUpperCase();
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
  refocus();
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
  healthData = data;
  drawTotals();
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
  if (data.backup_status === "failing") text += " " + t("Backups are failing.");
  else if (data.backup_status === "overdue") text += " " + t("No recent backup.");
  if (data.offload_pending > 0 && data.offload_status !== "ok") text += " " + t("{n} segments wait for offload.", { n: data.offload_pending });
  // usage-caps: meters at 80 %, 95 % or their cap.
  for (const m of data.usage_warnings || []) {
    text += " " + t(m.level >= 100 ? "Data and storage: {what} reached its cap." : "Data and storage: {what} is at {percent}% of its cap.",
      { what: usageMeterLabel(m), percent: Math.floor(m.percent) });
  }
  if ($("health").textContent !== text) $("health").textContent = text;
  // The totals above the list say the rest; the full text appears when
  // something needs attention.
  $("health").hidden = data.storage_status === "ok" && ["ok", "starting", "idle"].includes(data.recording_status) &&
    !["failing", "overdue"].includes(data.backup_status) && !(data.offload_pending > 0 && data.offload_status !== "ok") && !(data.usage_warnings || []).length;
}

// clockLength writes a recorded time as HH:MM:SS; a whole day is 24:00:00.
function clockLength(seconds) {
  const s = Math.round(seconds);
  return [Math.floor(s / 3600), Math.floor(s / 60) % 60, s % 60].map((n) => String(n).padStart(2, "0")).join(":");
}

async function loadDaily() {
  const data = await request("/api/daily-archive");
  dailyRules = data.rules;
  dailyDays = data.days;
  dailyConfigured = data.archive_configured;
  dailyIndexes = Boolean(data.indexes);
  $("daily-state").textContent = t(data.archive_configured
    ? "A day is archived {hours} hours after it ends (UTC). Archive.org uploads are available."
    : "A day is archived {hours} hours after it ends (UTC). Archive.org is not configured: days are kept locally, and those to be uploaded there wait for its keys.", { hours: data.grace_hours });
  const extras = [];
  if (data.metadata_limit > 0) extras.push(t("Archive.org description updates in the last 24 hours: {count} of {limit}.", { count: data.metadata_writes_24h, limit: data.metadata_limit }));
  if (data.archive_configured && !data.update_days) extras.push(t("Automatic updates of uploaded days are off (settings)."));
  const queue = data.archive_queue || {};
  if (queue.reason === "paused_auth") extras.push(t("The Archive.org queue is paused because the keys were rejected."));
  else if (queue.reason && queue.reason !== "idle" && queue.next_allowed_at) extras.push(t("Next Archive.org upload: {time} ({reason}).", { time: new Date(queue.next_allowed_at).toLocaleString(), reason: t(queueReasons[queue.reason] || queue.reason) }));
  if (queue.skipped_duplicates) extras.push(t("Skipped because already on Archive.org: {count} files ({size}).", { count: queue.skipped_duplicates, size: formatBytes(queue.bytes_saved) }));
  if (extras.length) $("daily-state").textContent += " " + extras.join(" ");
  renderDailyDestinations(data.destinations || []);
  // Unsaved input belongs to the chosen station and goes when that is gone.
  const chosenStation = $("daily-station").value;
  updateOptions($("daily-station"), Array.from($("station-select").options).map((option) => [option.value, option.textContent]));
  if ($("daily-station").value !== chosenStation || !formInUse($("daily-form"))) fillDailyForm();
  const rows = $("daily-rows");
  const refocus = redrawRows(rows);
  if (!refocus) return;
  for (const day of data.days) {
    const row = document.createElement("tr");
    row.dataset.key = `${day.station_id}/${day.day}`;
    cell(row, day.day);
    cell(row, day.station);
    const recorded = clockLength(day.recorded_seconds);
    if (day.status === "hourly") {
      const done = (day.parts || []).filter((part) => part.part.startsWith("h") && ["verified", "empty"].includes(part.status)).length;
      cell(row, t("{done} of 24 hours uploaded", { done }));
    } else {
      cell(row, day.gap_count ? t("{recorded}, {gaps} gaps", { recorded, gaps: day.gap_count }) : recorded);
    }
    let status = day.error ? `${t(day.status)}: ${t(day.error)}` : t(day.status);
    if (day.update_error) status += ` – ${t(day.update_error)}`;
    cell(row, status);
    const metadata = day.metadata;
    let described = "—";
    if (metadata) {
      described = t(metadataLabels[metadata.status] || metadata.status);
      if (metadata.error) described += `: ${t(metadata.error)}`;
    }
    cell(row, described).className = "muted";
    const actions = cell(row, "");
    for (const file of day.files) {
      if (file.status === "superseded") continue;
      if (file.status === "skipped_duplicate" && file.duplicate_of) {
        const line = document.createElement("small");
        const existing = document.createElement("a");
        existing.href = `https://archive.org/details/${encodeURIComponent(file.duplicate_of)}`;
        existing.target = "_blank";
        existing.rel = "noopener noreferrer";
        existing.textContent = file.duplicate_of;
        line.append(`${dailyFileLabel(file)}: ${t("already on Archive.org:")} `, existing);
        actions.append(line, " ");
        continue;
      }
      if (file.status === "conflict" && currentUser && currentUser.role === "admin") {
        const line = document.createElement("small");
        line.textContent = `${dailyFileLabel(file)}: ${t(file.error)} `;
        line.append(button(t("Upload as revision"), async () => {
          await request(`/api/daily-archive/files/${encodeURIComponent(file.id)}/resolve`, "POST", { action: "revision" });
          await loadDaily();
        }), " ", button(t("Skip"), async () => {
          await request(`/api/daily-archive/files/${encodeURIComponent(file.id)}/resolve`, "POST", { action: "skip" });
          await loadDaily();
        }));
        actions.append(line, " ");
        continue;
      }
      if (file.status === "removed") {
        for (const copy of file.copies || []) {
          const line = document.createElement("small");
          line.className = "copy-line";
          line.textContent = `${dailyFileLabel(file)} – ${copy.destination === "ftp" ? "FTP" : "S3"}: ${t(copy.status)}`;
          actions.append(line, " ");
        }
        continue;
      }
      const link = document.createElement("a");
      link.href = `/api/daily-archive/files/${encodeURIComponent(file.id)}/download`;
      link.textContent = dailyFileLabel(file);
      actions.append(link, " ");
      for (const copy of file.copies || []) {
        const line = document.createElement("small");
        line.className = "copy-line";
        const where = copy.destination === "ftp" ? "FTP" : "S3";
        line.textContent = copy.error && copy.status !== "verified" ? `${where}: ${t(copy.status)} – ${t(copy.error)}` : `${where}: ${t(copy.status)}`;
        actions.append(line, " ");
      }
      if (currentUser && currentUser.role === "admin") {
        actions.append(button(t("Share ({hours} h)", { hours: data.share_link_hours }), async () => {
          try {
            const share = await request(`/api/daily-archive/files/${encodeURIComponent(file.id)}/share`, "POST", {});
            showShareLink($("daily-share-result"), share);
          } catch (err) {
            $("daily-share-result").textContent = err.message;
          }
        }), " ");
      }
    }
    if (day.item_id && ["verified", "updating"].includes(day.status)) {
      const link = document.createElement("a");
      link.href = `https://archive.org/details/${encodeURIComponent(day.item_id)}`;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = "Archive.org";
      actions.append(link, " ");
    }
    const retryable = day.unpublished || ["failed", "empty", "skipped", "deleted"].includes(day.status) ||
      (["verified", "updating", "hourly"].includes(day.status) && (day.files.some((file) => file.status === "failed") ||
        (day.parts || []).some((part) => part.status === "failed") || (metadata && metadata.status === "failed")));
    if (currentUser && currentUser.role === "admin" && day.item_id && ["verified", "updating"].includes(day.status)) {
      actions.append(button(t("Refresh"), async () => {
        try {
          await request(`/api/daily-archive/days/${day.station_id}/${day.day}/refresh`, "POST", {});
          notice(t("Update queued."));
          await loadDaily();
        } catch (err) { notice(err.message); }
      }), " ");
    }
    if (retryable) {
      actions.append(button(t("Retry"), async () => {
        await request(`/api/daily-archive/days/${day.station_id}/${day.day}/retry`, "POST", {});
        await loadDaily();
      }));
    }
    if (["pending", "failed", "hourly"].includes(day.status)) {
      actions.append(button(t("Skip"), async () => {
        await request(`/api/daily-archive/days/${day.station_id}/${day.day}/skip`, "POST", {});
        await loadDaily();
      }));
    }
    if (isAdmin() && day.status !== "pending") {
      actions.append(button(t("Rename title"), () => renameDay(day)));
      if (!["rendering", "uploading", "hourly", "updating"].includes(day.status)) {
        const remove = button(t("Delete"), () => deleteDay(day, data.remote_delete_enabled));
        remove.className = "danger";
        actions.append(remove);
      }
    }
    rows.appendChild(row);
  }
  refocus();
}

function fillDailyForm() {
  delete $("daily-form").dataset.unsaved;
  const id = Number($("daily-station").value);
  const rule = dailyRules.find((item) => item.station_id === id);
  $("daily-enabled").checked = rule ? rule.enabled : false;
  $("daily-format").value = rule ? rule.format : "auto";
  $("daily-first").value = rule ? rule.first_day : new Date().toISOString().slice(0, 10);
  $("daily-upload").checked = rule ? rule.upload : false;
  $("daily-prefix").value = rule ? rule.item_prefix : "";
  $("daily-delete").checked = rule ? rule.delete_after_verify : false;
  $("daily-delete-recordings").checked = rule ? rule.delete_recordings : false;
  $("daily-period").value = rule && rule.period ? rule.period : "day";
  $("daily-update-metadata").checked = rule ? rule.update_metadata : true;
  $("daily-late-transcripts").checked = rule ? rule.late_transcripts : false;
  $("daily-late-audio").checked = rule ? rule.late_audio : false;
  $("daily-skip-partial").checked = rule ? rule.skip_partial : false;
  $("daily-upload-clips").checked = rule ? Boolean(rule.upload_clips) : false;
  $("daily-upload-indexes").checked = rule ? rule.upload_indexes !== false : true;
  $("daily-index-links").hidden = !dailyIndexes || !id;
  for (const format of ["html", "json", "csv"]) $(`daily-index-${format}`).href = `/api/stations/${id}/index.${format}`;
  $("daily-rights").checked = false;
  $("daily-password").value = "";
  for (const box of $("daily-destinations").querySelectorAll("input[type=checkbox]")) {
    box.checked = Boolean(rule && (rule.destinations || []).includes(box.value));
    box.disabled = !box.dataset.configured && !box.checked;
  }
  // A target that is no longer configured stays usable while it is ticked, so
  // that the rule can be saved without it.
  $("daily-upload").disabled = !dailyConfigured && !$("daily-upload").checked;
  updateDailyFields();
}

// selectedDailyDestinations are the ticked private copy destinations.
function selectedDailyDestinations() {
  return Array.from($("daily-destinations").querySelectorAll("input[type=checkbox]:checked")).map((box) => box.value);
}

// updateDailyFields shows the deletion options when anything is copied,
// and the password field when a deletion option is newly turned on.
function updateDailyFields() {
  $("daily-upload-fields").hidden = !$("daily-upload").checked;
  const copies = $("daily-upload").checked || selectedDailyDestinations().length > 0;
  $("daily-after-fields").hidden = !copies;
  const rule = dailyRules.find((item) => item.station_id === Number($("daily-station").value));
  const newly = copies && (($("daily-delete").checked && !(rule && rule.delete_after_verify)) ||
    ($("daily-delete-recordings").checked && !(rule && rule.delete_recordings)) ||
    ($("daily-delete-recordings").checked && $("daily-upload").checked && $("daily-period").value === "hour" && rule && rule.period !== "hour"));
  $("daily-password-field").hidden = !newly;
}

// renderDailyDestinations builds one checkbox per destination, once.
function renderDailyDestinations(destinations) {
  const box = $("daily-destinations");
  const key = JSON.stringify(destinations.map((d) => [d.name, d.configured]));
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  const ticked = selectedDailyDestinations();
  for (const old of box.querySelectorAll("div")) old.remove();
  for (const d of destinations) {
    const div = document.createElement("div");
    const input = document.createElement("input");
    input.type = "checkbox";
    input.id = `daily-dest-${d.name}`;
    input.value = d.name;
    input.dataset.configured = d.configured ? "1" : "";
    input.checked = ticked.includes(d.name);
    input.disabled = !d.configured && !input.checked;
    input.addEventListener("change", updateDailyFields);
    const label = document.createElement("label");
    label.htmlFor = input.id;
    label.textContent = (d.name === "ftp" ? t("Copy each day to the FTP server (private)") : t("Copy each day to S3 storage (private)")) +
      (d.configured ? "" : " " + t("(not configured)"));
    div.append(input, label);
    if (d.configured && d.grade === "size") {
      const small = document.createElement("small");
      small.textContent = t("Checked by size only, so it never allows deleting local files.");
      div.appendChild(small);
    }
    box.appendChild(div);
  }
}

$("daily-station").addEventListener("change", fillDailyForm);
for (const id of ["daily-upload", "daily-delete", "daily-delete-recordings", "daily-period"]) $(id).addEventListener("change", updateDailyFields);

// The shown states of a day's Archive.org description and of the upload
// queue.
const metadataLabels = { init: "checking", current: "up to date", pending: "update waiting", writing: "updating",
  failed: "update failed", held: "not updated automatically" };
const queueReasons = { min_interval: "minimum interval", item_spacing: "spacing per item", slowdown_backoff: "Archive.org asked to slow down",
  over_limit: "Archive.org is busy", daily_cap: "daily file limit reached", paused_auth: "keys rejected", paused_manual: "paused by an administrator",
  rate_limited: "waiting to retry", cap_reached: "data cap reached", idle: "idle" };

// dailyFileLabel names a day file by kind and part.
function dailyFileLabel(file) {
  if (file.kind === "audio" && /^h\d\d$/.test(file.part || "")) return t("Hour {hour}", { hour: file.part.slice(1) });
  if (file.kind === "audio" && /^late\d\d$/.test(file.part || "")) return t("Later addition {n}", { n: Number(file.part.slice(4)) });
  if (file.kind === "meta") {
    const name = file.filename || "";
    if (name.endsWith("-tracks.json")) return t("Track list (JSON)");
    if (name.endsWith("-programmes.json")) return t("Programmes (JSON)");
    if (name.endsWith("-guide.xmltv")) return t("Programme guide (XMLTV)");
    if (name.endsWith(".cue")) return t("CUE sheet");
    return t("Metadata file");
  }
  const label = t(uploadKindLabels[file.kind] || "Notes");
  const language = file.kind === "translation" && /-transcript\.([a-z-]+)\.txt$/i.exec(file.filename || "");
  return language ? `${label} (${language[1]})` : label;
}
$("daily-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const upload = $("daily-upload").checked;
    const destinations = selectedDailyDestinations();
    const copies = upload || destinations.length > 0;
    if (upload && !confirm(t("Every archived day of this station will be uploaded to Archive.org and become public. Continue?"))) return;
    const rule = dailyRules.find((item) => item.station_id === Number($("daily-station").value));
    if (!upload && rule && rule.upload && dailyDays.some((day) => day.station_id === rule.station_id && day.files.some((file) => file.status === "pending")) &&
      !confirm(t("Days of this station still wait to be uploaded to Archive.org. If you turn uploading off they stay on this server and will not be uploaded later either, even if you turn it on again. Continue?"))) return;
    const period = upload ? $("daily-period").value : "day";
    if (period === "hour" && !(rule && rule.period === "hour") &&
      !confirm(t("Every finished hour of this station will be uploaded to Archive.org and become public. Continue?"))) return;
    const lateTranscripts = upload && $("daily-late-transcripts").checked;
    const lateAudio = upload && $("daily-late-audio").checked;
    if ((lateTranscripts && !(rule && rule.late_transcripts) || lateAudio && !(rule && rule.late_audio)) &&
      !confirm(t("Transcripts and recovered audio will be added to this station's public Archive.org items. Continue?"))) return;
    const uploadClips = upload && $("daily-upload-clips").checked;
    if (uploadClips && !(rule && rule.upload_clips) &&
      !confirm(t("Every finished clip of this station will be uploaded to Archive.org and become public. Continue?"))) return;
    await request("/api/daily-archive/rules", "POST", {
      station_id: Number($("daily-station").value), enabled: $("daily-enabled").checked, upload,
      item_prefix: $("daily-prefix").value, format: $("daily-format").value, first_day: $("daily-first").value,
      delete_after_verify: copies && $("daily-delete").checked, delete_recordings: copies && $("daily-delete-recordings").checked,
      rights_confirmed: upload && $("daily-rights").checked, destinations,
      password: $("daily-password-field").hidden ? "" : $("daily-password").value,
      period, update_metadata: upload && $("daily-update-metadata").checked, late_transcripts: lateTranscripts, late_audio: lateAudio,
      skip_partial: upload && $("daily-skip-partial").checked, upload_clips: uploadClips,
      upload_indexes: $("daily-upload-indexes").checked
    });
    $("daily-password").value = "";
    notice(t("Daily archive settings saved."));
    await loadDaily();
    fillDailyForm();
  } catch (err) { notice(err.message); }
});

function destinationName(name) {
  if (name === "archiveorg") return "Archive.org";
  return name === "ftp" ? "FTP" : "S3";
}

// copySource describes a copy's source for the table.
function copySource(source) {
  const [kind, id] = String(source).split(":");
  if (kind === "export") return t("Clip {id}", { id });
  if (kind === "segment") return t("Segment {id}", { id });
  if (kind === "index") return t("Archive index");
  return t("Day file");
}

async function deleteRemoteCopy(copy) {
  let confirmed = false;
  for (;;) {
    const answer = await confirmDestructive({
      message: t("Delete the copy {name} at {destination}? This cannot be undone.", { name: copy.target, destination: destinationName(copy.destination) }),
      extra: confirmed ? t("No other matching copy could be confirmed; delete it anyway") : "",
      password: "always" });
    if (!answer) return;
    if (confirmed && !answer.extra) return;
    try {
      await request(`/api/destination-uploads/${encodeURIComponent(copy.id)}/delete-remote`, "POST",
        { password: answer.password, last_copy_confirmed: confirmed && answer.extra });
      notice(t("The remote copy will be deleted."));
      await loadDestinations();
      return;
    } catch (err) {
      if (!confirmed && err.message === t("No other matching copy could be confirmed")) { confirmed = true; continue; }
      throw err;
    }
  }
}

async function loadDestinations() {
  const [state, uploads] = await Promise.all([request("/api/destinations"), request("/api/uploads")]);
  destinationList = state.destinations || [];
  const configured = destinationList.filter((d) => d.configured);
  $("destinations-state").textContent = configured.length
    ? t("Configured: {list}.", { list: configured.map((d) => d.label || destinationName(d.name)).join(", ") })
    : t("No private destination is configured.");
  updateOptions($("send-destination"), configured.map((d) => [d.name, d.label || destinationName(d.name)]));
  const admin = currentUser && currentUser.role === "admin";
  for (const field of $("send-form").querySelectorAll("input,select,button")) field.disabled = !configured.length || !admin;
  const rows = $("upload-rows");
  const refocus = redrawRows(rows);
  if (!refocus) return;
  for (const copy of uploads.uploads || []) {
    if (copy.destination === "archiveorg") continue;
    const row = document.createElement("tr");
    row.dataset.key = copy.id;
    cell(row, destinationName(copy.destination));
    cell(row, copySource(copy.source));
    cell(row, copy.target);
    let status = t(copy.status);
    if (copy.verify_grade) status += ` (${t(copy.verify_grade)})`;
    if (copy.local_state && copy.local_state !== "kept") status += ` · ${t("local copy: {state}", { state: t(copy.local_state) })}`;
    cell(row, copy.error ? `${status}: ${t(copy.error)}` : status);
    const actions = cell(row, "");
    if (admin) {
      const act = (label, action) => button(label, async () => {
        await request(`/api/destination-uploads/${encodeURIComponent(copy.id)}/${action}`, "POST", {});
        await loadDestinations();
      });
      if (copy.status === "failed") actions.append(act(t("Retry"), "retry"), " ");
      if (["pending", "failed", "deleting"].includes(copy.status)) actions.append(act(t("Cancel"), "cancel"), " ");
      if (copy.status === "verified" && copy.local_state === "removed" && copy.source.startsWith("export:")) {
        actions.append(act(t("Restore"), "restore"), " ");
      }
      if (["verified", "failed", "uncertain"].includes(copy.status) && !["removing", "restoring"].includes(copy.local_state)) {
        actions.append(button(t("Delete remote copy"), () => deleteRemoteCopy(copy)));
      }
    }
    rows.appendChild(row);
  }
  refocus();
}

$("send-type").addEventListener("change", () => {
  const segment = $("send-type").value === "segment";
  $("send-clip-field").hidden = segment;
  $("send-segment-field").hidden = !segment;
  $("send-move-field").hidden = segment;
  if (segment) $("send-move").checked = false;
  $("send-password-field").hidden = !$("send-move").checked;
});
$("send-move").addEventListener("change", () => { $("send-password-field").hidden = !$("send-move").checked; });
$("send-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const segment = $("send-type").value === "segment";
    const selected = segment ? $("send-segment").value : $("send-clip").value;
    if (!selected) throw new Error(segment ? t("Load a timeline and choose a finalized segment.") : t("Choose a finished clip."));
    const body = { destination: $("send-destination").value };
    if (!segment) { body.move = $("send-move").checked; body.password = $("send-password").value; }
    await request(segment ? `/api/segments/${encodeURIComponent(selected)}/send` : `/api/exports/${encodeURIComponent(selected)}/send`, "POST", body);
    $("send-password").value = "";
    notice(t("The copy has been queued."));
    await loadDestinations();
  } catch (err) { notice(err.message); }
});

// ---- Uploads and Archive.org ----

const uploadKinds = { clip: "Clip", segment: "Segment", daily: "Day file", index: "Index file", copy: "Private copy" };

function uploadTime(iso) {
  return iso ? new Date(iso).toLocaleString() : "—";
}

// openDailyRule shows the daily archive rule form for a station.
function openDailyRule(stationId) {
  $("daily-station").value = String(stationId);
  fillDailyForm();
  showPage("uploads");
  $("daily-settings").open = true;
  $("daily-settings").scrollIntoView({ block: "start" });
  $("daily-station").focus();
}

// uploadKindLabels name the kinds of files counted per station in the
// uploads overview.
const uploadKindLabels = { audio: "Audio", notes: "Notes", transcript: "Transcript", subtitles: "Subtitles", summary: "Summary",
  translation: "Translation", meta: "Metadata files", index: "Archive index", titlelog: "Title logs", clip: "Clips", segment: "Segments" };

async function loadUploads() {
  const data = await request("/api/uploads/overview");
  renderUploads(data);
  const queue = data.queue || {};
  const account = data.account;
  const accountLines = [];
  if (account) {
    accountLines.push(t(account.keys_set ? "Archive.org keys are set." : "Archive.org keys are not set."));
    if (account.restart_pending) accountLines.push(t("Saved settings wait to be applied."));
    if (account.last_check) {
      const state = account.last_check.failed ? t("the check failed") : account.last_check.over_limit ? t("over the limit") : t("within the limit");
      accountLines.push(t("Last check_limit: {time}, {state}.", { time: uploadTime(account.last_check.at), state }));
    }
    const configured = (data.destinations || []).filter((d) => d.configured).map((d) => d.label || destinationName(d.name));
    accountLines.push(configured.length ? t("Private copies: {list}.", { list: configured.join(", ") }) : t("No private copy destination is configured."));
  }
  if (data.paused) accountLines.push(t(queue.reason === "paused_manual" ? "Archive.org uploads are paused by an administrator." : "The Archive.org queue is paused because the keys were rejected."));
  $("uploads-account").textContent = accountLines.join(" ");
  $("uploads-account-actions").hidden = !account || !data.archive_configured;
  $("uploads-pause").hidden = Boolean(data.paused);
  $("uploads-resume").hidden = !data.paused;
  const queueLines = [t("Archive.org queue: {pending} waiting, {uploading} uploading, {verifying} waiting for verification, {unverified} unverified, {failed} failed.",
    { pending: queue.pending || 0, uploading: queue.uploading || 0, verifying: queue.verifying || 0, unverified: queue.unverified || 0, failed: (queue.failed || 0) + (queue.conflict || 0) })];
  if (queue.next_allowed_at) queueLines.push(t("Next Archive.org upload: {time} ({reason}).", { time: uploadTime(queue.next_allowed_at), reason: t(queueReasons[queue.reason] || queue.reason) }));
  if (queue.daily_file_cap) queueLines.push(t("Archive.org files today: {count} of {limit}.", { count: queue.files_today || 0, limit: queue.daily_file_cap }));
  if (!data.archive_configured) queueLines.push(t("Archive.org is not configured on the server."));
  $("uploads-queue").textContent = queueLines.join(" ");
  const bytes = $("uploads-bytes");
  bytes.replaceChildren();
  for (const b of data.bytes || []) {
    const row = document.createElement("tr");
    cell(row, destinationName(b.destination));
    cell(row, formatBytes(b.today));
    cell(row, formatBytes(b.last_30_days));
    bytes.appendChild(row);
  }
  const stations = $("uploads-stations");
  const refocusStations = redrawRows(stations);
  if (refocusStations) {
    for (const u of data.stations || []) {
      const row = document.createElement("tr");
      row.dataset.key = String(u.station_id);
      cell(row, u.parent_id ? "↳ " + u.name : u.name);
      cell(row, u.local_only ? t("local only") : u.destinations.map(destinationName).join(" + "));
      const frequency = [];
      if (u.frequency === "day") frequency.push(t("daily, {hours} h after the day ends", { hours: data.grace_hours }));
      if (u.frequency === "hour") frequency.push(t("hourly, {minutes} min after the hour ends", { minutes: u.hour_delay_minutes }));
      if (u.clips) frequency.push(t("clips uploaded automatically"));
      cell(row, frequency.join("; ") || "—");
      cell(row, u.has_rule ? [t(u.format === "flac" ? "FLAC" : u.format === "original" ? "recorded codec" : "automatic"), u.item_prefix].filter(Boolean).join(" · ") : "—");
      const extras = cell(row, u.has_rule ? [u.update_metadata ? t("description updates") : "", u.upload_indexes ? t("metadata and index files") : "",
        u.late_transcripts ? t("transcripts, summaries and translations") : ""].filter(Boolean).join(", ") || t("none") : "—");
      const files = (u.files || []).filter((f) => f.uploaded > 0 || f.waiting > 0);
      if (files.length) {
        const detail = document.createElement("div");
        detail.className = "muted";
        detail.textContent = files.map((f) => t("{kind}: {uploaded} uploaded, {waiting} waiting", { kind: t(uploadKindLabels[f.kind] || f.kind), uploaded: f.uploaded, waiting: f.waiting })).join("; ");
        extras.appendChild(detail);
      }
      cell(row, u.delete_recordings ? t("local source removal requested after verified offload") : u.delete_day_files ? t("day files deleted after verification") : t("everything kept"));
      cell(row, uploadTime(u.last_upload));
      const next = cell(row, uploadTime(u.next_upload));
      if (u.next_reason) next.textContent += ` (${t(u.next_reason === "paused" ? "paused" : u.next_reason === "cap_reached" ? "usage cap reached" : "pacing")})`;
      cell(row, String(u.failures || 0));
      const actions = cell(row, "");
      if (isAdmin()) actions.appendChild(button(t("Edit"), () => openDailyRule(u.station_id)));
      stations.appendChild(row);
    }
    refocusStations();
  }
  const recent = $("uploads-recent");
  recent.replaceChildren();
  for (const item of data.recent || []) {
    const li = document.createElement("li");
    const link = document.createElement("a");
    link.href = `https://archive.org/details/${encodeURIComponent(item.item_id)}`;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    link.textContent = item.item_id;
    li.append(link, ` – ${uploadTime(item.at)}`);
    recent.appendChild(li);
  }
  if (!recent.children.length) {
    const li = document.createElement("li");
    li.textContent = t("No verified Archive.org upload yet.");
    recent.appendChild(li);
  }
  const failures = $("uploads-failures");
  const refocus = redrawRows(failures);
  if (!refocus) return;
  for (const f of data.failures || []) {
    const row = document.createElement("tr");
    row.dataset.key = f.id;
    cell(row, t(uploadKinds[f.kind] || f.kind));
    cell(row, f.target);
    cell(row, f.error ? t(f.error) : t(f.status));
    cell(row, uploadTime(f.updated_at));
    const actions = cell(row, "");
    if (isAdmin()) {
      if (f.retry) actions.append(button(t("Retry"), async () => {
        await request(`/api/uploads/jobs/${encodeURIComponent(f.id)}/retry`, "POST", {});
        notice(t("Queued again."));
        await loadUploads();
      }), " ");
      if (f.skip) actions.append(button(t("Skip"), async () => {
        if (!confirm(t("Skip this upload? Local files are kept."))) return;
        await request(`/api/uploads/jobs/${encodeURIComponent(f.id)}/skip`, "POST", {});
        notice(t("Skipped; local files are kept."));
        await loadUploads();
      }));
    }
    failures.appendChild(row);
  }
  refocus();
}

$("uploads-pause").addEventListener("click", async () => {
  try {
    if (!confirm(t("Pause all Archive.org uploads until you resume them?"))) return;
    await request("/api/archiveorg/pause", "POST", {});
    await loadUploads();
  } catch (err) { notice(err.message); }
});
$("uploads-resume").addEventListener("click", async () => {
  try {
    await request("/api/archiveorg/resume", "POST", {});
    await loadUploads();
  } catch (err) { notice(err.message); }
});

async function refresh() {
  if (!authenticated || polling) return;
  polling = true;
  try { await Promise.all([loadStations(), loadClipOptions(), loadClips(), loadShares(), loadPublishing(), loadHealth(), loadTranscripts(), loadTranscriptionPlus(), loadLLM(), loadDestinations(), loadUsage()]); await loadDaily(); await loadUploads(); await loadManagement(); if ($("capacity-details").open) await loadCapacity(); if (!$("epg-details").hidden && $("epg-details").open) await loadEPGSources(); }
  catch (err) { notice(err.message); }
  finally { polling = false; markScrollable(); }
}

// applyStationLink opens a shared link: ?station=ID, optionally with
// date=YYYY-MM-DD (the day to load) and t=RFC3339 (the moment to point at,
// without starting playback).
async function applyStationLink() {
  const query = new URLSearchParams(location.search);
  const station = query.get("station");
  if (station && /^[1-9][0-9]*$/.test(station) &&
      Array.from($("station-select").options).some((option) => option.value === station)) {
    if ($("station-select").value !== station) {
      $("station-select").value = station;
      $("station-select").dispatchEvent(new Event("change"));
    }
    const date = query.get("date");
    if (date && /^\d{4}-\d{2}-\d{2}$/.test(date) && !Number.isNaN(Date.parse(`${date}T00:00:00Z`))) $("day").value = date;
    await loadTimeline();
    const moment = query.get("t");
    const pattern = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?(Z|[+-]\d{2}:\d{2})$/;
    const ms = moment && pattern.test(moment) ? Date.parse(moment) : NaN;
    if (Number.isFinite(ms)) {
      setInstantInput($("play-time"), ms);
      if (timeline) timeline.setCursor(ms);
    }
  } else if (currentPage === "listen" && station === null && $("station-select").value && !lastTimeline) await loadTimeline();
}

$("login-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const data = await request("/api/auth/login", "POST", { identifier: $("identifier").value, password: $("password").value });
    $("password").value = "";
    $("identity").textContent = t("Logged in: {identifier}", { identifier: data.user.identifier });
    currentUser = data.user;
    showSettingsFor(data.user);
    $("login-section").hidden = true;
    $("app").hidden = false;
    authenticated = true;
    notice("");
    openPages();
    await refresh();
    await applyStationLink();
  } catch (err) { notice(err.message); }
});

$("logout").addEventListener("click", async () => {
  try {
    await request("/api/auth/logout", "POST", {});
    showLogin();
    // The next user sees the stored settings, not this unsaved input.
    for (const form of document.querySelectorAll("form[data-unsaved]")) delete form.dataset.unsaved;
    notice(t("Logged out."));
  } catch (err) { notice(err.message); }
});

$("credentials-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  try {
    await request("/api/auth/credentials", "POST", { current_password: $("current-password").value,
      new_identifier: $("new-identifier").value, new_password: $("new-password").value });
    form.reset();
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
  if (c.directory) parts.push(...describeChannel(c));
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
    case "ogg": return t("Track titles: yes, in Ogg comments") + sample;
    case "hls-daterange": return t("Track titles: yes, in the HLS playlist");
    case "hls-id3": return t("Track titles: yes, in HLS ID3 tags");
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
    line.className = ["icy", "ogg", "hls-daterange", "hls-id3"].includes(c.metadata) ? "finder-titles ok" : "finder-titles";
    line.textContent = titles;
    item.appendChild(line);
  }
  if (c.alternates && c.alternates.length) {
    const line = document.createElement("small");
    line.textContent = t("Also reachable as: {list}", { list: c.alternates.join(", ") });
    item.appendChild(line);
  }
  // Only a real station name is filled in, never an address fragment.
  item.appendChild(button(t("Use"), () => useStreamAddress(c.url, groupName)));
  if (extraSourcesPossible()) {
    item.appendChild(button(t("Add as extra stream"), () => addSource({ stream_url: c.url,
      label: [finderCodec(c), rate ? `${Math.round(rate / 1000)}k` : ""].filter(Boolean).join(" ").slice(0, 40) || "extra" })));
  }
  if (c.stream_server && typeof observerMountsButton === "function") item.appendChild(observerMountsButton(c.url));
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
    // Channels of one directory station keep the directory's channel order;
    // other variants go from the highest bit rate down.
    const channels = members.every((c) => c.directory && c.directory.station_id === members[0].directory.station_id);
    members.sort((a, b) => channels ? a.directory.channel - b.directory.channel
      : (b.bit_rate || b.directory_bit_rate || 0) - (a.bit_rate || a.directory_bit_rate || 0));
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
    if (members.some((c) => c.directory)) facts.push(t("listed on onlinestream.live"));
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

// ---- Settings (admins) ----
function showSettingsFor(user) {
  const admin = user && user.role === "admin";
  $("settings-section").hidden = !admin;
  $("settings-find").hidden = !admin;
  $("epg-details").hidden = !admin;
  $("backup-details").hidden = !admin;
  $("manage-section").hidden = !admin;
  $("manage-from-timeline").hidden = !admin;
  // Other users keep the identifier that the administrator gave them.
  $("new-identifier-field").hidden = !admin;
  $("new-identifier").value = admin || !user ? "" : user.identifier;
  if (admin) loadSettings().catch(() => {});
}

// settingsData is the last answer of the server, settingItems what the rows
// were drawn from.
let settingsData = null;
let settingItems = new Map();
let settingsSaving = false;
let settingsApplying = false;
let settingsRun = 0; // the newest request for the settings
let settingsLogin = 0; // changes when they are forgotten

// forgetSettings empties the settings, what was typed into them and the
// passwords from the page: the next user of the tab must not find them.
function forgetSettings() {
  settingsRun++;
  settingsLogin++;
  settingsData = null;
  settingItems = new Map();
  settingTexts.clear();
  stopFinding();
  settingsSaving = settingsApplying = false;
  $("settings-groups").replaceChildren();
  $("settings-load-error").hidden = true;
  $("settings-load-error").textContent = "";
  for (const input of document.querySelectorAll("#app input[type=password], dialog input[type=password]")) input.value = "";
  $("usage-form").reset();
  delete $("usage-form").dataset.unsaved;
  configDocument = null;
  $("config-file").value = "";
  $("config-diff").replaceChildren();
  $("config-secret-warning").hidden = true;
  $("config-apply").disabled = true;
  drawSettingChanges();
}

// drawSettingBadges says where the value of a row comes from, unless it is the
// default, and whether it waits for Apply.
function drawSettingBadges(row) {
  const item = settingItems.get(row.dataset.setting);
  const origin = item.bootstrap || item.locked ? "fixed" : !row.dataset.reset ? item.source : item.environment_set ? "environment" : "default";
  const source = row.querySelector(".source");
  source.textContent = { fixed: t("environment only"), web: t("saved here"), environment: t("from environment"), default: t("default") }[origin];
  source.hidden = origin === "default";
  row.querySelector(".waiting").hidden = !item.pending;
}

// selects reports whether the value of a setting is several of its choices.
function selects(item) { return Boolean(item.choices) && (item.kind === "order" || item.kind === "list"); }

// capsField is the field of the form "Change the caps" for a setting. That
// form is the only editor of its settings: it applies them without a restart.
function capsField(key) { return $("usage-form").querySelector(`[data-usage-key="${key}"]`); }

// settingText is a value of a setting in the words of the interface.
function settingText(item, value) {
  if (item.kind === "bool") return value === "true" ? t("on") : t("off");
  if (item.kind === "choice") {
    const option = Array.from(capsField(item.key)?.options || []).find((other) => other.value === value);
    return option ? option.textContent : (item.key === "OASA_LANGUAGE" && ownLanguageName(value)) || value || t("off");
  }
  return (selects(item) ? value.split(",").join(", ") : value) || t("empty");
}

// settingHint is the line at a field: what is allowed, and the default.
function settingHint(item) {
  if (item.kind === "secret") return "";
  const { min, max } = item;
  const parts = [];
  // The largest size only keeps numbers in range; it says nothing to a person.
  if (max && (item.kind !== "size" || sizeBytes(max) < 2 ** 60)) parts.push(`${min} – ${max}`);
  else if (min && min !== "0") parts.push(`≥ ${min}`);
  if (item.default || item.value) parts.push(`${t("default")}: ${settingText(item, item.default)}`);
  return parts.join(" · ");
}

function settingField(item) {
  const field = document.createElement(item.kind === "choice" ? "select" : item.multiline ? "textarea" : selects(item) ? "div" : "input");
  field.id = `setting-${item.key}`;
  field.dataset.key = item.key;
  if (item.kind === "bool") {
    field.type = "checkbox";
  } else if (item.kind === "choice") {
    for (const choice of item.choices) field.add(new Option(settingText(item, choice), choice));
  } else if (selects(item)) {
    field.className = "choices";
    field.setAttribute("role", "group");
    field.setAttribute("aria-labelledby", `setting-${item.key}-label`);
    for (const choice of item.choices) {
      const label = document.createElement("label");
      const box = document.createElement("input");
      const name = document.createElement("span");
      box.type = "checkbox";
      box.dataset.choice = choice;
      name.translate = false;
      label.append(box, name);
      field.appendChild(label);
    }
    field.addEventListener("input", (event) => {
      const chosen = field.dataset.chosen.split(",").filter((choice) => choice && choice !== event.target.dataset.choice);
      if (event.target.checked) chosen.push(event.target.dataset.choice);
      setFieldValue(field, chosen.join(","));
    });
  } else {
    field.autocomplete = "off";
    field.autocapitalize = "none";
    field.spellcheck = false;
    if (item.multiline) field.rows = 8;
    if (["number", "duration", "size"].includes(item.kind)) field.className = "short";
    // The number keypads of phones have no minus sign.
    if (item.kind === "number" && !String(item.min || "").startsWith("-")) field.inputMode = item.step ? "decimal" : "numeric";
    if (item.kind === "secret") {
      field.type = "password";
      field.placeholder = item.is_set ? t("set; type to replace") : t("not set");
      for (const name of ["data-1p-ignore", "data-lpignore", "data-bwignore"]) field.setAttribute(name, "true");
    } else field.placeholder = item.default || item.example || "";
  }
  return field;
}

// fieldValue and setFieldValue are the only readers and writers of the
// fields of the settings; a value is written as it is saved.
function fieldValue(field) {
  const item = settingItems.get(field.dataset.key);
  if (item.kind === "bool") return String(field.checked);
  if (item.kind === "choice") return field.value;
  // Spaces alone are not a new secret: the server would read them as "clear".
  if (item.kind === "secret") return field.value.trim() ? field.value : "";
  // Only the search in directories can be switched off with an empty choice.
  if (selects(item)) return field.dataset.chosen || (item.key === "OASA_STREAM_DIRECTORIES" ? "none" : "");
  const text = field.value.trim();
  if (item.multiline) {
    try { return JSON.stringify(JSON.parse(text)); } catch { return text; }
  }
  // A decimal comma is read as a point. "9,500" may mean nine thousand five
  // hundred: it stays as typed and is refused, not read as 9.5.
  if (item.kind !== "number" || !item.step || /^[+-]?[1-9]\d*,\d{3}$/.test(text)) return text;
  return text.replace(",", ".");
}

function setFieldValue(field, value) {
  const item = settingItems.get(field.dataset.key);
  if (item.kind === "bool") {
    field.checked = value === "true";
    field.parentElement.querySelector(".state").textContent = field.checked ? t("on") : t("off");
  } else if (selects(item)) {
    const chosen = value.split(",").map((choice) => choice.trim()).filter((choice) => item.choices.includes(choice));
    if (item.kind === "list") chosen.sort((a, b) => item.choices.indexOf(a) - item.choices.indexOf(b));
    field.dataset.chosen = chosen.join(",");
    for (const box of field.querySelectorAll("input")) {
      const place = chosen.indexOf(box.dataset.choice);
      box.checked = place >= 0;
      box.nextElementSibling.textContent = item.kind === "order" && place >= 0 ? `${place + 1}. ${box.dataset.choice}` : box.dataset.choice;
    }
  } else if (item.multiline) {
    try { field.value = JSON.stringify(JSON.parse(value), null, 2); } catch { field.value = value; }
  } else field.value = value;
}

const durationUnits = { ns: 1e-9, us: 1e-6, "µs": 1e-6, "μs": 1e-6, ms: 1e-3, s: 1, m: 60, h: 3600 };

// durationSeconds and sizeBytes read what the server reads, or return NaN.
function durationSeconds(text) {
  const match = /^([+-]?)((?:(?:\d+\.?\d*|\.\d+)(?:ns|us|µs|μs|ms|s|m|h))+|0)$/.exec(text);
  if (!match) return NaN;
  let seconds = 0;
  for (const [, number, unit] of match[2].matchAll(/([\d.]+)([a-zµμ]+)/g)) seconds += Number(number) * durationUnits[unit];
  return match[1] === "-" ? -seconds : seconds;
}

function sizeBytes(text) {
  const match = /^([+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?)\s*(TiB|GiB|MiB|KiB|TB|GB|MB|KB|B)?$/.exec(text);
  return match ? Number(match[1]) * { TiB: 2 ** 40, GiB: 2 ** 30, MiB: 2 ** 20, KiB: 2 ** 10, TB: 1e12, GB: 1e9, MB: 1e6, KB: 1e3, B: 1 }[match[2] || "B"] : NaN;
}

// settingProblem tells why the server will refuse a value, or returns "".
// It looks only at what the definition says; the server checks the rest.
function settingProblem(item, value) {
  const { key, min, max } = item;
  const outside = (number, read) => Number.isNaN(number) || (min && number < read(min)) || (max && number > read(max));
  if (selects(item)) return value || !item.default ? "" : `${key} must be one of: ${item.choices.join(", ")}`;
  if (value === "") return "";
  if (item.multiline) {
    let problem = "[…]";
    try { if (Array.isArray(JSON.parse(value))) return ""; } catch (err) { problem = err.message; }
    return `${key} must be a JSON array of ${key === "OASA_STATIONS" ? "stations" : "servers"}: ${problem}`;
  }
  if (item.kind === "number") {
    const form = item.step ? /^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$/ : /^[+-]?\d+$/;
    if (outside(form.test(value) ? Number(value) : NaN, Number)) return `${key} must be a ${item.step ? "number" : "whole number"} from ${min} to ${max}`;
  }
  if (item.kind === "duration" && outside(durationSeconds(value), durationSeconds)) {
    return `${key} must be a duration between ${min} and ${max}, e.g. ${item.default || item.example}`;
  }
  if (item.kind === "size") {
    const bytes = sizeBytes(value);
    if (item.default) return outside(bytes, sizeBytes) ? `${key} must be a size of at least ${min}, e.g. ${item.default}` : "";
    if (Number.isNaN(bytes) || bytes < 0 || (max && bytes > sizeBytes(max))) return `${key} must be a size such as 9GB, or empty`;
    if (Math.trunc(bytes) !== 0 && min && bytes < sizeBytes(min)) return `${key} must be at least ${min}`;
  }
  return "";
}

// settingRow draws one setting: its name with the key and the badges, the
// field with its hint and buttons, and the help.
function settingRow(item) {
  const id = `setting-${item.key}`;
  const caps = capsField(item.key);
  const fixed = item.bootstrap || item.locked;
  const add = (parent, tag, className, text = "") => {
    const el = document.createElement(tag);
    if (className) el.className = className;
    el.textContent = text;
    parent.appendChild(el);
    return el;
  };
  const row = document.createElement("div");
  row.className = "setting";
  row.dataset.setting = item.key;
  if (item.sensitive) row.dataset.sensitive = "1";
  const name = add(row, "div", "setting-name");
  const label = add(name, caps || selects(item) ? "div" : "label", "label", (item.sensitive ? "🔒 " : "") + t(item.label));
  label.id = `${id}-label`;
  if (label.tagName === "LABEL") label.htmlFor = id;
  const facts = add(name, "p", "setting-facts");
  const link = add(facts, "a", "setting-key");
  link.href = `#setup-${item.key}`;
  add(link, "code", "", item.key);
  add(facts, "span", "badge source");
  add(facts, "span", "badge waiting", t("waiting for Apply"));
  drawSettingBadges(row);
  const control = add(row, "div", "setting-control");
  let field;
  if (caps) {
    field = add(control, "p", "setting-value", item.value || item.kind === "choice" ? settingText(item, item.value || "") : "–");
    field.id = id;
    field.tabIndex = -1;
    const form = add(control, "a", "", t("Change the caps"));
    form.href = "#setup-storage";
    form.setAttribute("aria-label", `${t("Change the caps")}: ${t(item.label)}`);
    form.addEventListener("click", (event) => { event.preventDefault(); openCaps(item.key); });
  } else {
    field = settingField(item);
    if (item.kind === "bool") {
      // The word is a part of the switch: a tap on it counts, too.
      const place = add(control, "label", "switch");
      place.appendChild(field);
      add(place, "span", "state").setAttribute("aria-hidden", "true");
    } else if (item.kind === "secret") add(control, "div", "with-button").appendChild(field);
    else control.appendChild(field);
    setFieldValue(field, item.kind === "secret" ? "" : item.kind === "choice" ? item.value || item.default : item.value || "");
    field.dataset.initial = fieldValue(field);
    if (item.multiline) row.classList.add("tall");
  }
  const hint = settingHint(item);
  if (hint) add(control, "span", "setting-hint", hint).id = `${id}-hint`;
  if (fixed && !caps) {
    for (const input of selects(item) ? field.querySelectorAll("input") : [field]) input.disabled = true;
  } else if (!caps) {
    row.dataset.editable = "1";
    if (item.kind === "secret") {
      // Only what was typed now can be shown; a saved secret never gets here.
      const show = button(t("Show"), () => {
        field.type = field.type === "password" ? "text" : "password";
        show.setAttribute("aria-pressed", String(field.type === "text"));
      });
      show.className = "show";
      show.setAttribute("aria-pressed", "false");
      show.setAttribute("aria-label", `${t("Show")}: ${t(item.label)}`);
      field.after(show);
      if (item.is_set) {
        const clear = add(control, "label", "setting-clear");
        const box = add(clear, "input");
        box.type = "checkbox";
        box.dataset.clear = item.key;
        box.setAttribute("aria-label", `${t("clear")}: ${t(item.label)}`);
        clear.append(t("clear"));
      }
    }
    const text = item.environment_set ? t("Use environment") : t("Use default");
    const reset = button(text, () => useFallback(row));
    reset.classList.add("use-fallback");
    reset.setAttribute("aria-label", `${text}: ${t(item.label)}`);
    control.appendChild(reset);
  }
  if (item.help) add(row, "small", "", t(item.help)).id = `${id}-help`;
  const described = [hint && `${id}-hint`, item.help && `${id}-help`].filter(Boolean);
  if (described.length) field.setAttribute("aria-describedby", described.join(" "));
  return row;
}

// foldable tells whether a setting may wait under "More options": it is for
// tuning, and nobody has changed it.
function foldable(item) { return Boolean(item.advanced) && item.source === "default" && !item.pending; }

// renderSettings draws the settings. While one of them is in use only a save
// draws them again; the focus then stays on the same setting. What is typed
// and not saved stays, too. sent has the rows of a save as they were sent:
// those that are still the same are saved now.
function renderSettings(data, sent) {
  settingsData = data;
  const loadError = $("settings-load-error");
  loadError.hidden = !data.load_error;
  loadError.textContent = data.load_error ? t(data.load_error) : "";
  const groups = $("settings-groups");
  const active = groups.contains(document.activeElement) ? document.activeElement : null;
  if (active && !sent) { drawSettingChanges(); return; }
  const inUse = active && active.closest(".setting")?.dataset.setting;
  const typed = settingRows().map(rowState).filter((state) => (sent ? !sameState(state, sent.get(state.key)) : state.edited));
  settingItems = new Map(data.settings.map((item) => [item.key, item]));
  settingTexts.clear();
  const drawn = new Map();
  for (const item of data.settings) {
    let fieldset = drawn.get(item.group);
    if (!fieldset) {
      fieldset = document.createElement("fieldset");
      fieldset.className = "settings-group";
      fieldset.dataset.group = item.group;
      const legend = document.createElement("legend");
      // A search shows the groups of all pages together.
      const page = setupTabs.find((tab) => tab.id === tabOfGroup(item.group));
      if (page.label !== item.group) {
        const place = document.createElement("span");
        place.className = "place";
        place.textContent = `${t(page.label)} › `;
        place.hidden = true;
        legend.appendChild(place);
      }
      legend.append(t(item.group));
      fieldset.appendChild(legend);
      const panelName = { Telegram: "telegram-panel", "Storage destinations": "destinations-panel" }[item.group];
      if (panelName) {
        const panel = document.createElement("div");
        panel.id = panelName;
        fieldset.appendChild(panel);
      }
      drawn.set(item.group, fieldset);
    }
    fieldset.appendChild(settingRow(item));
  }
  for (const fieldset of drawn.values()) {
    const rows = Array.from(fieldset.querySelectorAll(".setting")).filter((row) => foldable(settingItems.get(row.dataset.setting)));
    if (!rows.length) continue;
    const more = button(`${t("More options")} (${rows.length})`, () => toggleMore(fieldset.dataset.group));
    more.className = "more";
    for (const row of rows) row.dataset.more = "1";
    fieldset.append(more, ...rows);
  }
  groups.replaceChildren(...drawn.values());
  loadTelegramPanel().catch(() => {});
  loadDestinationsPanel().catch(() => {});
  for (const state of typed) restoreRow(state);
  drawSettingChanges();
  drawParts();
  if (inUse) focusSetting(inUse);
  if (wantedSetting) showPage("setup", settingItems.has(wantedSetting) ? wantedSetting : currentTab);
}

async function loadDestinationsPanel() {
  const panel = $("destinations-panel");
  if (!panel) return;
  const data = await request("/api/destinations");
  panel.replaceChildren();
  for (const d of data.destinations || []) {
    const p = document.createElement("p");
    if (!d.configured) {
      p.textContent = d.name === "ftp" ? t("FTP: not configured.") : t("S3: not configured.");
      panel.appendChild(p);
      continue;
    }
    p.textContent = d.encrypted ? `${d.label} · ${t("Encrypted")}` : d.label;
    if (d.warning) {
      const warning = document.createElement("span");
      warning.className = "warning";
      warning.textContent = t(d.warning);
      p.append(" ", warning);
    }
    const test = button(t("Test connection"), async () => {
      $("destination-test-result").textContent = t("Testing…");
      const result = await request(`/api/destinations/${d.name}/test`, "POST", {});
      const lines = result.steps.map((step) => `${t(step.step)}: ${step.ok ? t("ok") : t("failed")}${step.error ? ` – ${t(step.error)}` : ""}`);
      if (result.public_read) lines.push(t("Warning: the bucket allows public reads."));
      $("destination-test-result").textContent = lines.join(" · ");
    });
    test.id = `destination-test-${d.name}`;
    p.append(" ", test);
    panel.appendChild(p);
  }
  const result = document.createElement("p");
  result.id = "destination-test-result";
  result.setAttribute("aria-live", "polite");
  panel.appendChild(result);
}

// loadSettings asks for the settings again. An answer that is older than
// another request or the logout is dropped; a save draws them itself.
async function loadSettings() {
  if (settingsSaving) return;
  const run = ++settingsRun;
  const data = await request("/api/settings");
  if (run === settingsRun) renderSettings(data);
}

// saveSettings sends everything that was changed. Refused values are shown
// at their settings; nothing is sent while the page knows of a wrong one.
async function saveSettings() {
  if (settingsSaving || settingsApplying) return;
  const changes = settingChanges();
  if (!changes.length) throw new Error(t("Nothing was changed."));
  const wrong = changes.filter((change) => !change.reset)
    .map((change) => ({ setting: change.key, detail: settingProblem(settingItems.get(change.key), change.value) })).filter((problem) => problem.detail);
  if (wrong.length) { showSettingErrors(wrong); return; }
  const sent = new Map(settingRows().map((row) => [row.dataset.setting, rowState(row)]));
  const body = { values: {}, reset: [], password: $("settings-password").value };
  for (const change of changes) if (change.reset) body.reset.push(change.key); else body.values[change.key] = change.value;
  const login = settingsLogin;
  settingsRun++;
  settingsSaving = true;
  drawSettingChanges();
  try {
    const answer = await request("/api/settings", "POST", body);
    const data = await request("/api/settings");
    if (login !== settingsLogin) return;
    $("settings-password").value = "";
    passwordWanted = false;
    settingsSaving = false;
    renderSettings(data, sent);
    notice(answer.restart_required ? t("Settings saved. Apply them to take effect.") : t("Settings saved."));
  } catch (err) {
    if (login !== settingsLogin) return;
    const refused = err.data?.errors || (err.data?.setting ? [err.data] : []);
    if (refused.length) { showSettingErrors(refused); return; }
    if (err.status === 403 || err.data?.detail === "Wrong current password") askSettingsPassword();
    throw err;
  } finally {
    if (login === settingsLogin) { settingsSaving = false; drawSettingChanges(); }
  }
}

async function applySettings() {
  if (settingsApplying || settingsSaving) return;
  if (!confirm(t("Applying restarts the worker: recordings pause for a few seconds and resume by themselves. Continue?"))) return;
  const listen = settingsData && settingsData.settings.find((item) => item.key === "OASA_LISTEN");
  settingsApplying = true;
  drawSettingChanges();
  try {
    const before = (await request("/api/settings")).started_at;
    await request("/api/settings/apply", "POST", {});
    // A restart may take 90 seconds. The old worker answers until it has stopped
    // its recorders; the new one has another start time.
    for (let i = 0; i < 100; i++) {
      await new Promise((resolve) => setTimeout(resolve, 1000));
      if (!settingsApplying) return; // logged out meanwhile
      try {
        const data = await request("/api/settings");
        if (data.started_at === before) continue;
        settingsApplying = false;
        // A reload would lose what was typed while the worker restarted.
        if (unsavedInput()) { renderSettings(data); return; }
        location.reload();
        return;
      } catch { /* still restarting, or the address changed */ }
    }
    notice(t("The worker did not answer here. If you changed the listen address, open it: {address}", { address: listen ? listen.value : "" }));
  } finally {
    if (settingsApplying) { settingsApplying = false; drawSettingChanges(); }
  }
}

async function loadTelegramPanel() {
  const panel = $("telegram-panel");
  if (!panel) return;
  const data = await request("/api/telegram");
  panel.replaceChildren();
  const status = document.createElement("p");
  if (!data.configured) {
    status.textContent = t("The bot is off: set a bot token, allowed users and chats, and either a webhook secret or polling as the way updates arrive, then save and apply.");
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
    cell(row, decisionText(recorder.decision) || "–");
    cell(row, recorder.cpu_percent >= 0 ? `${recorder.cpu_percent.toFixed(1)}%` : "–");
    cell(row, recorder.input_kbps ? `${recorder.input_kbps} kbit/s` : "–");
    cell(row, recorder.output_kbps ? `${recorder.output_kbps} kbit/s` : "–");
    rows.appendChild(row);
  }
  renderLimits(data);
}
$("capacity-details").addEventListener("toggle", () => {
  if ($("capacity-details").open) loadCapacity().catch((err) => notice(err.message));
});
$("load-retention").addEventListener("click", () => loadRetention().catch((err) => notice(err.message)));
$("retention-details").addEventListener("toggle", () => {
  if ($("retention-details").open) loadRetention().catch((err) => notice(err.message));
});

// ---- Backups and offload (admins) ----
function formatDuration(seconds) {
  if (seconds % 3600 === 0) return `${seconds / 3600} h`;
  if (seconds % 60 === 0) return `${seconds / 60} min`;
  return `${seconds} s`;
}

const backupStatusTexts = { verified: "verified", skipped: "unchanged, not uploaded", failed: "failed", pruned: "removed by retention",
  restored: "restored from this backup", requested: "queued", running: "running" };

async function loadBackups() {
  const data = await request("/api/backups");
  const b = data.backup;
  let state;
  if (!b.enabled) state = t("Backups are not configured.");
  else if (b.state === "failing") state = t("Backups are failing: {error}", { error: t(b.error || "details are in the server log") });
  else {
    state = t("Backups to {destination} every {interval}, keeping {keep} copies; last successful backup {time}.", {
      destination: b.destination, interval: formatDuration(b.interval_sec), keep: b.keep,
      time: b.last_success_at ? formatStamp(b.last_success_at, "UTC") : t("none") });
    if (b.state === "overdue") state += " " + t("No recent backup.");
  }
  const backupState = $("backup-state");
  backupState.textContent = state;
  backupState.className = b.state === "failing" || b.state === "overdue" ? "warning" : "";
  $("backup-run").disabled = !b.enabled || b.running;
  const rows = $("backup-rows");
  rows.replaceChildren();
  for (const item of b.recent || []) {
    const row = document.createElement("tr");
    cell(row, formatStamp(item.created_at, "UTC")).title = item.object_key || "";
    cell(row, formatFileSize(item.size_bytes)).className = "num";
    cell(row, t(backupStatusTexts[item.status] || item.status));
    cell(row, item.error ? t(item.error) : item.requested_by);
    rows.appendChild(row);
  }
  const o = data.offload;
  let offload;
  if (!o.enabled) offload = t("Offload is not configured.");
  else {
    offload = t("Offload to {destination}: {verified} segments uploaded ({bytes}), {pending} waiting, {failed} failed.", {
      destination: o.destination, verified: o.verified, bytes: formatBytes(o.remote_bytes), pending: o.pending, failed: o.failed });
    offload += " " + (o.delete_local ? t("Local copies are deleted {keep} after recording.", { keep: formatDuration(o.local_keep_sec) }) : t("Local copies are kept."));
    if (o.hydrated) offload += " " + t("Downloaded for playback: {n} ({bytes} of {limit}).", { n: o.hydrated, bytes: formatBytes(o.hydrated_bytes), limit: formatBytes(o.cache_limit_bytes) });
    const d = o.remote_deletions || {};
    if (d.kept || d.deleted) offload += " " + t("Remote copies of deleted recordings: {kept} kept, {deleted} deleted.", { kept: d.kept || 0, deleted: d.deleted || 0 });
    if (data.restore.reindex_skipped) offload += " " + t("The last re-index skipped {n} damaged objects or objects waiting for deletion; the server log lists them.", { n: data.restore.reindex_skipped });
    if (o.error) offload += " " + t(o.error);
    else if (o.last_error && (o.pending || o.failed)) offload += " " + t(o.last_error);
  }
  const offloadState = $("offload-state");
  offloadState.textContent = offload;
  offloadState.className = o.state === "backlog" || o.state === "failing" ? "warning" : "";
  $("offload-retry").disabled = !o.enabled;
  $("offload-reindex").disabled = !o.enabled;
  const r = data.restore;
  $("restore-state").hidden = !r.restored_from;
  if (r.restored_from) {
    $("restore-state").textContent = t("This database was restored from {source} at {time}; {n} later segments were re-indexed from the destination.", {
      source: r.restored_from, time: r.restored_at ? formatStamp(r.restored_at, "UTC") : "–", n: r.reindexed_segments || 0 });
  }
}

$("backup-details").addEventListener("toggle", () => {
  if ($("backup-details").open) loadBackups().catch((err) => notice(err.message));
});
$("backup-refresh").addEventListener("click", () => loadBackups().catch((err) => notice(err.message)));
$("backup-run").addEventListener("click", async () => {
  try {
    await request("/api/backups/run", "POST", {});
    notice(t("A backup has been queued."));
    await loadBackups();
  } catch (err) { notice(err.message); }
});
$("offload-retry").addEventListener("click", async () => {
  try {
    const data = await request("/api/offload/retry", "POST", {});
    notice(t("{n} uploads will be retried.", { n: data.segments }));
    await loadBackups();
  } catch (err) { notice(err.message); }
});
$("offload-reindex").addEventListener("click", async () => {
  if (!confirm(t("The destination is listed day by day to find segments missing from this database. This makes requests to the storage provider. Continue?"))) return;
  try {
    await request("/api/offload/reindex", "POST", {});
    notice(t("The re-index has been queued."));
  } catch (err) { notice(err.message); }
});

// ---- Configuration export and import (admins) ----
let configDocument = null;

function saveJSON(name, value) {
  const blob = new Blob([JSON.stringify(value, null, 2) + "\n"], { type: "application/json" });
  const link = document.createElement("a");
  link.href = URL.createObjectURL(blob);
  link.download = name;
  document.body.appendChild(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(link.href), 1000);
}

$("config-export").addEventListener("click", async () => {
  try {
    const secrets = $("config-secrets").checked;
    const data = secrets
      ? await request("/api/config/export", "POST", { include_secrets: true, password: $("config-password").value })
      : await request("/api/config/export");
    saveJSON(`oasa-config-${new Date().toISOString().slice(0, 19).replace(/[-:]/g, "")}Z.json`, data);
    $("config-secret-warning").hidden = !data.contains_secrets;
    if (secrets) $("config-password").value = "";
  } catch (err) { notice(err.message); }
});

function showConfigDiff(diff) {
  const list = $("config-diff");
  list.replaceChildren();
  const add = (text) => { const item = document.createElement("li"); item.textContent = text; list.appendChild(item); };
  for (const change of diff.settings) {
    if (change.reason === "locked") add(t("Setting {key} is not imported, because it is locked to the environment on this server: {value}", { key: change.key, value: change.to || "•••" }));
    else if (change.reason === "file") add(t("Setting {key} is not imported, because a program or file it needs does not exist on this server: {value}", { key: change.key, value: change.to }));
    else if (change.action === "skip") add(t("Setting {key} is not imported, because a password or key it needs is not set on this server: {value}", { key: change.key, value: change.to }));
    else add(t("Setting {key}: {from} → {to}", { key: change.key, from: change.from || "–", to: change.to || "•••" }));
  }
  for (const change of diff.stations) {
    if (change.action === "create") add(t("New station: {slug}", { slug: change.key }));
    else add(t("Station {slug} changes: {fields}", { slug: change.key, fields: (change.fields || []).join(", ") }));
  }
  for (const change of diff.rules) add(t("Daily archive rule of {slug} changes", { slug: change.key }));
  for (const change of diff.servers || []) {
    if (change.action === "create") add(t("New observed server: {url}", { url: change.key }));
    else add(t("Observed server {url} changes", { url: change.key }));
  }
  for (const change of diff.options || []) add(t("Options of {slug} change: {fields}", { slug: change.key, fields: (change.fields || []).join(", ") }));
  if (!list.children.length) add(t("Nothing to change."));
}

$("config-preview").addEventListener("click", async () => {
  const file = $("config-file").files[0];
  if (!file) { notice(t("Choose a configuration file first.")); return; }
  try {
    configDocument = JSON.parse(await file.text());
  } catch { notice(t("The file is not an OASA configuration.")); return; }
  try {
    const data = await request("/api/config/import", "POST", { document: configDocument, dry_run: true });
    showConfigDiff(data.diff);
    $("config-secret-warning").hidden = !data.contains_secrets;
    $("config-apply").disabled = false;
  } catch (err) { configDocument = null; $("config-apply").disabled = true; notice(err.message); }
});

$("config-apply").addEventListener("click", async () => {
  if (!configDocument) return;
  try {
    const data = await request("/api/config/import", "POST", { document: configDocument, dry_run: false, password: $("config-password").value });
    $("config-password").value = "";
    $("config-apply").disabled = true;
    configDocument = null;
    showConfigDiff(data.diff);
    notice(data.restart_required ? t("Configuration imported. Apply the settings to take effect.") : t("Configuration imported."));
    loadSettings().catch(() => {});
    loadUsage().catch(() => {});
    loadStations().catch(() => {});
  } catch (err) { notice(err.message); }
});

$("load-timeline").addEventListener("click", () => { loadTimeline().catch((err) => notice(err.message)); });
$("station-select").addEventListener("change", () => {
  lastTimeline = null;
  stopLiveReload();
  if (timeline) { timeline.clear(); timeline.setPlayhead(null); }
  $("tl").hidden = true;
  syncInputZone();
  playGeneration++;
  playback = null;
  updateOptions($("publish-segment"), []);
  updateOptions($("send-segment"), []);
  $("audio").pause();
  $("playing-track").textContent = t("The title of the programme being played is unknown.");
  $("playing-programme").textContent = "";
  $("playing-programme").hidden = true;
  $("programme-rows").replaceChildren();
  $("programme-empty").hidden = true;
  $("track-rows").replaceChildren();
  $("segment-rows").replaceChildren();
  for (const id of ["tracks-txt", "tracks-csv", "tracks-json", "titles-tracklist", "titles-timestamps"]) $(id).removeAttribute("href");
  $("timeline-summary").textContent = "";
  $("listen-empty").hidden = true;
  if (authenticated && currentPage === "listen") loadTimeline().catch((err) => notice(err.message));
});
$("play-form").addEventListener("submit", (event) => {
  event.preventDefault();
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
    const clip = { station_id: Number($("station-select").value), start_time: start,
      end_time: end, title: $("clip-title").value, format: $("clip-format").value,
      channels: $("clip-channels").value, sample_rate: Number($("clip-sample-rate").value) || 0 };
    if (!$("clip-bitrate-field").hidden && $("clip-bitrate").value) clip.bitrate = $("clip-bitrate").value;
    await request("/api/exports/slice", "POST", clip);
    notice(t("The clip has been queued for processing."));
    await loadClips(1);
  } catch (err) { notice(err.message); }
});

$("clip-newer").addEventListener("click", () => { loadClips(clipPage - 1).catch((err) => notice(err.message)); });
$("clip-older").addEventListener("click", () => { loadClips(clipPage + 1).catch((err) => notice(err.message)); });

$("clip-format").addEventListener("change", updateClipFields);
for (const id of ["clip-start", "clip-end"]) {
  $(id).addEventListener("input", showClipOnTimeline);
  $(id).addEventListener("change", showClipOnTimeline);
}
$("clip-sample-rate").addEventListener("change", updateClipFields);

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

// ---- Programme guide (EPG) ----

// confirmDestructive asks for confirmation in #confirm-dialog. opts:
// message, extra (label of an optional checkbox), password ("never",
// "always" or "extra": only when the checkbox is ticked) and typed (text the
// user must type). It resolves to {extra, password} or null when cancelled.
function confirmDestructive(opts) {
  const dialog = $("confirm-dialog");
  const passwordMode = opts.password || "never";
  if (!dialog || typeof dialog.showModal !== "function") {
    if (!confirm(opts.message)) return Promise.resolve(null);
    const extra = Boolean(opts.extra) && confirm(opts.extra);
    const needsPassword = passwordMode === "always" || (passwordMode === "extra" && extra);
    const password = needsPassword ? prompt(t("Current password")) || "" : "";
    return Promise.resolve({ extra, password });
  }
  $("confirm-message").textContent = opts.message;
  $("confirm-extra-field").hidden = !opts.extra;
  $("confirm-extra").checked = false;
  $("confirm-extra-label").textContent = opts.extra || "";
  $("confirm-typed-field").hidden = !opts.typed;
  $("confirm-typed-label").textContent = opts.typedLabel || t("Type the name to confirm");
  $("confirm-typed").value = "";
  $("confirm-ok").textContent = opts.okLabel || t("Confirm");
  $("confirm-password").value = "";
  const updatePassword = () => {
    $("confirm-password-field").hidden = !(passwordMode === "always" || (passwordMode === "extra" && $("confirm-extra").checked));
  };
  updatePassword();
  $("confirm-extra").onchange = updatePassword;
  return new Promise((resolve) => {
    dialog.onclose = () => {
      const ok = dialog.returnValue === "ok" && (!opts.typed || $("confirm-typed").value === opts.typed);
      const result = ok ? { extra: $("confirm-extra").checked, password: $("confirm-password").value } : null;
      $("confirm-password").value = "";
      resolve(result);
    };
    dialog.returnValue = "";
    dialog.showModal();
  });
}

// programmeLane is the visual timeline's view of the programme guide.
function programmeLane(data) {
  return ((data && data.programmes) || []).map((p) => {
    const start = new Date(p.start_time);
    const end = new Date(p.end_time);
    const total = (end.getTime() - start.getTime()) / 1000;
    return { id: p.id, title: p.title, start, end, observed: Boolean(p.observed), estimated: Boolean(p.end_estimated),
      recordedFraction: total > 0 ? Math.min(1, (Number(p.recorded_seconds) || 0) / total) : 0 };
  });
}

function programmeClock(ms, zone) {
  return OasaTime.wall(ms, zone).slice(11, 16);
}

function programmeRecorded(p) {
  const total = (Date.parse(p.end_time) - Date.parse(p.start_time)) / 1000;
  const recorded = Number(p.recorded_seconds) || 0;
  if (!(total > 0) || recorded <= 0) return { text: t("Not recorded"), partial: true };
  if (recorded >= total - 1) return { text: t("Fully recorded"), partial: false };
  return { text: t("Partly recorded ({percent}%)", { percent: Math.floor((100 * recorded) / total) }), partial: true };
}

function programmeClipTitle(p) {
  return `${p.title} – ${p.start_time.slice(0, 16).replace("T", " ")} UTC`;
}

function fillClipFromProgramme(p, startMs, endMs) {
  setInstantInput($("clip-start"), startMs);
  setInstantInput($("clip-end"), endMs);
  $("clip-title").value = programmeClipTitle(p);
  showClipOnTimeline();
  showPage("listen");
  $("clip-form").scrollIntoView({ block: "start" });
}

// clipProgramme queues a clip of a whole programme; when it is not
// completely recorded, the clip form gets the recorded part instead.
async function clipProgramme(p) {
  const format = ["mp3", "opus", "flac"].includes($("clip-format").value) ? $("clip-format").value : "mp3";
  const response = await fetch(`/api/epg/programmes/${encodeURIComponent(p.id)}/clip`, {
    method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ format }) });
  let data;
  try { data = await response.json(); } catch { data = {}; }
  if (response.ok) {
    notice(t("The clip has been queued for processing."));
    await loadClips(1);
    return;
  }
  if (response.status === 401) showLogin();
  if (response.status === 400 && data.detail === "The programme is not completely recorded" && data.first_audio_time) {
    // Recorded times are finer than the form's milliseconds: the start is
    // rounded up into the recording and the end is cut off.
    const start = OasaTime.firstMs(data.first_audio_time);
    fillClipFromProgramme(p, start, Date.parse(data.first_part_end));
    notice(t("The programme is not completely recorded; the clip form has the first recorded part. Check the times and create the clip."));
    return;
  }
  throw new Error(data.detail ? t(data.detail) : t("Request failed ({status}).", { status: response.status }));
}

function renderProgrammes(data, zone) {
  const rows = $("programme-rows");
  rows.replaceChildren();
  const list = (data && data.programmes) || [];
  $("programme-empty").hidden = !data || !data.window || list.length > 0;
  const admin = currentUser && currentUser.role === "admin";
  for (const p of list) {
    const start = Date.parse(p.start_time);
    const end = Date.parse(p.end_time);
    if (Number.isNaN(start) || Number.isNaN(end)) continue;
    const row = document.createElement("tr");
    const zoneLabel = zone === "UTC" ? "UTC" : OasaTime.offsetLabel(OasaTime.offsetMinutes(start, zone));
    const time = cell(row, `${programmeClock(start, zone)}–${p.end_estimated ? "≈" : ""}${programmeClock(end, zone)} ${zoneLabel}`);
    time.title = `${p.start_time} – ${p.end_time}`;
    time.setAttribute("translate", "no");
    const title = cell(row, p.title);
    if (p.observed) title.classList.add("programme-observed");
    title.title = p.observed ? t("Observed from stream titles") : t("Announced by {source}", { source: p.source_label || p.source_kind });
    const extra = [p.subtitle, p.source_label].filter(Boolean).join(" · ");
    if (extra) {
      const small = document.createElement("small");
      small.textContent = " " + extra;
      title.appendChild(small);
    }
    const recorded = programmeRecorded(p);
    const recordedCell = cell(row, recorded.text);
    if (recorded.partial) recordedCell.classList.add("programme-partial");
    const actions = cell(row, "");
    const play = button(t("Play from start"), () => {
      const target = p.first_audio_time || p.start_time;
      setInstantInput($("play-time"), OasaTime.firstMs(target));
      if (timeline) timeline.setCursor(OasaTime.firstMs(target));
      return playAt(target);
    });
    play.disabled = !p.first_audio_time;
    actions.append(play, button(t("Clip"), () => fillClipFromProgramme(p, start, end)));
    if (admin) actions.append(button(t("Create clip"), () => clipProgramme(p)));
    rows.appendChild(row);
  }
  if (data && data.programmes_truncated) notice(t("Only the first {n} programmes are shown.", { n: list.length }));
}

function showProgramme(result) {
  const element = $("playing-programme");
  const p = result && result.programme;
  const text = p && p.title ? t("Programme: {title}", { title: p.title }) : "";
  element.hidden = !text;
  if (element.textContent !== text) element.textContent = text;
}

const epgKindGroups = { xmltv: "epg-xmltv-fields", html: "epg-html-fields", stream: "epg-rule-fields", hls_id3: "epg-hls-fields" };
let epgSources = [];

function showEPGKindFields(kind) {
  for (const group of document.querySelectorAll(".epg-kind-fields")) group.hidden = true;
  if (epgKindGroups[kind]) $(epgKindGroups[kind]).hidden = false;
  if (kind === "hls_id3") $("epg-rule-fields").hidden = false;
  $("epg-url-field").hidden = kind === "stream" || kind === "hls_id3";
}

function epgKindLabel(kind) {
  const option = [...$("epg-kind").options].find((item) => item.value === kind);
  return option ? option.textContent : kind;
}

function epgRuleRows() {
  return [...document.querySelectorAll("#epg-rules .epg-rule")];
}

function addEPGRule(rule) {
  const rows = epgRuleRows();
  if (rows.length >= 20) throw new Error(t("At most 20 rules."));
  const copy = rows[0].cloneNode(true);
  for (const element of copy.querySelectorAll("[id]")) element.removeAttribute("id");
  for (const label of copy.querySelectorAll("label")) label.removeAttribute("for");
  for (const input of copy.querySelectorAll("input, select")) {
    input.setAttribute("aria-label", t("Rule {n}", { n: rows.length + 1 }) + ": " + input.parentElement.querySelector("label").textContent);
  }
  fillEPGRule(copy, rule || {});
  $("epg-rules").appendChild(copy);
}

function fillEPGRule(row, rule) {
  row.querySelector(".epg-rule-pattern").value = rule.pattern || "";
  row.querySelector(".epg-rule-title").value = rule.title || "";
  row.querySelector(".epg-rule-mode").value = rule.mode === "marker" ? "marker" : "span";
  row.querySelector(".epg-rule-max").value = rule.max_minutes || 240;
}

function epgConfigFromForm() {
  const kind = $("epg-kind").value;
  const zone = $("epg-timezone").value.trim();
  const rules = epgRuleRows().map((row) => ({
    pattern: row.querySelector(".epg-rule-pattern").value,
    title: row.querySelector(".epg-rule-title").value,
    mode: row.querySelector(".epg-rule-mode").value,
    max_minutes: Number(row.querySelector(".epg-rule-max").value) || 240,
  })).filter((rule) => rule.pattern);
  switch (kind) {
    case "jsonld": case "ics": return zone ? { timezone: zone } : {};
    case "html": {
      const config = { item: $("epg-item").value, start: $("epg-start").value, title: $("epg-title-rule").value,
        time_layout: $("epg-time-layout").value || "15:04" };
      if ($("epg-end").value) config.end = $("epg-end").value;
      if ($("epg-description-rule").value) config.description = $("epg-description-rule").value;
      if (zone) config.timezone = zone;
      return config;
    }
    case "xmltv": {
      const config = {};
      if ($("epg-channel").value.trim()) config.channel = $("epg-channel").value.trim();
      if ($("epg-file").value.trim()) config.file = $("epg-file").value.trim();
      if ($("epg-language").value.trim()) config.language = $("epg-language").value.trim();
      if (zone) config.timezone = zone;
      return config;
    }
    case "stream": return { rules, backfill_hours: Number($("epg-backfill").value) || 48 };
    case "hls_id3": return { frame: $("epg-frame").value.trim(), rules};
  }
  return {};
}

function epgBodyFromForm() {
  const kind = $("epg-kind").value;
  const hours = Number($("epg-refresh").value);
  return { station_id: Number($("epg-station").value), kind, label: $("epg-label").value,
    url: kind === "stream" || kind === "hls_id3" ? "" : $("epg-url").value.trim(), config: epgConfigFromForm(),
    enabled: $("epg-enabled").checked, priority: Number($("epg-priority").value) || 0,
    refresh_seconds: hours > 0 ? Math.round(hours * 3600) : 0, user_agent: $("epg-user-agent").value };
}

function resetEPGForm() {
  const form = $("epg-source-form");
  form.reset();
  delete form.dataset.edit;
  $("epg-station").disabled = false;
  for (const row of epgRuleRows().slice(1)) row.remove();
  fillEPGRule(epgRuleRows()[0], {});
  showEPGKindFields($("epg-kind").value);
  $("epg-test-result").replaceChildren();
}

function fillEPGForm(source) {
  resetEPGForm();
  const form = $("epg-source-form");
  form.dataset.edit = String(source.id);
  const config = source.config || {};
  $("epg-station").value = String(source.station_id);
  $("epg-station").disabled = true;
  $("epg-kind").value = source.kind;
  $("epg-label").value = source.label || "";
  $("epg-url").value = source.url || "";
  $("epg-timezone").value = config.timezone || "";
  $("epg-priority").value = source.priority;
  $("epg-refresh").value = source.refresh_seconds ? String(source.refresh_seconds / 3600) : "";
  $("epg-user-agent").value = source.user_agent || "";
  $("epg-enabled").checked = source.enabled;
  $("epg-channel").value = config.channel || "";
  $("epg-file").value = config.file || "";
  $("epg-language").value = config.language || "";
  $("epg-item").value = config.item || "";
  $("epg-start").value = config.start || "";
  $("epg-end").value = config.end || "";
  $("epg-title-rule").value = config.title || "";
  $("epg-description-rule").value = config.description || "";
  $("epg-time-layout").value = config.time_layout || "";
  $("epg-backfill").value = config.backfill_hours || 48;
  $("epg-frame").value = config.frame || "";
  const rules = config.rules || [];
  if (rules.length) fillEPGRule(epgRuleRows()[0], rules[0]);
  for (const rule of rules.slice(1)) addEPGRule(rule);
  showEPGKindFields(source.kind);
  showPage("setup", "guides");
  $("epg-label").focus();
}

function showEPGTestResult(data) {
  const box = $("epg-test-result");
  box.replaceChildren();
  const summary = document.createElement("p");
  summary.textContent = t("{n} programmes found.", { n: data.count });
  box.appendChild(summary);
  if (data.programmes && data.programmes.length) {
    const list = document.createElement("ul");
    for (const p of data.programmes) {
      const item = document.createElement("li");
      item.textContent = `${OasaTime.range(Date.parse(p.start_time), Date.parse(p.end_time), "UTC")} ${p.title}`;
      list.appendChild(item);
    }
    box.appendChild(list);
  }
  for (const warning of data.warnings || []) {
    const p = document.createElement("p");
    p.className = "warning";
    p.textContent = t("Warning: {text}", { text: t(warning) });
    box.appendChild(p);
  }
  if (data.channels && data.channels.length) {
    const p = document.createElement("p");
    p.textContent = t("Channels in the guide (choose one):") + " ";
    for (const channel of data.channels) {
      p.appendChild(button(channel.name ? `${channel.name} (${channel.id})` : channel.id, () => { $("epg-channel").value = channel.id; }));
      p.appendChild(document.createTextNode(" "));
    }
    box.appendChild(p);
  }
}

async function testEPGSource(id) {
  $("epg-test-result").textContent = t("Testing…");
  try {
    const data = id ? await request(`/api/epg/sources/${id}/test`, "POST", {}) : await request("/api/epg/test", "POST", epgBodyFromForm());
    showEPGTestResult(data);
  } catch (err) {
    $("epg-test-result").textContent = err.message;
  }
}

async function deleteEPGSource(source) {
  const n = source.programmes || 0;
  const answer = await confirmDestructive({
    message: t("Delete this programme source? Its {n} stored programmes are kept unless you choose otherwise.", { n }),
    extra: n > 0 ? t("Also delete its {n} stored programmes? This cannot be undone.", { n }) : "",
    password: "extra" });
  if (!answer) return;
  if (answer.extra && !answer.password) throw new Error(t("Enter your current password to delete stored programmes."));
  await request(`/api/epg/sources/${source.id}`, "DELETE", { delete_programmes: answer.extra, current_password: answer.password });
  notice(t("The programme source has been deleted."));
  if ($("epg-source-form").dataset.edit === String(source.id)) resetEPGForm();
  await loadEPGSources();
}

async function loadEPGSources() {
  if (!currentUser || currentUser.role !== "admin") return;
  const data = await request("/api/epg/sources");
  epgSources = data.sources || [];
  $("epg-state").textContent = data.enabled
    ? t("Web sources are refreshed every {hours} hours by default, {days} days ahead.", { hours: Math.round(data.default_refresh_seconds / 360) / 10, days: data.days_ahead })
    : t("The programme guide is off (OASA_EPG).");
  const editing = $("epg-source-form").dataset.edit;
  updateOptions($("epg-station"), stationList.map((station) => [String(station.id), station.name]));
  if (editing) $("epg-station").value = String((epgSources.find((s) => String(s.id) === editing) || {}).station_id || "");
  const rows = $("epg-source-rows");
  const refocus = redrawRows(rows);
  if (!refocus) return;
  for (const source of epgSources) {
    const row = document.createElement("tr");
    row.dataset.key = String(source.id);
    cell(row, source.station);
    const kind = cell(row, epgKindLabel(source.kind));
    if (source.label) {
      const small = document.createElement("small");
      small.textContent = " " + source.label;
      kind.appendChild(small);
    }
    if (source.declared) {
      const small = document.createElement("small");
      small.textContent = " · " + t("Declared in OASA_STATIONS");
      kind.appendChild(small);
    }
    const address = cell(row, source.url || (source.config && source.config.file) || "");
    address.setAttribute("translate", "no");
    address.className = "epg-address";
    cell(row, source.last_success ? formatStamp(source.last_success, displayZone("UTC")) : t("Never"));
    cell(row, source.programmes).className = "num";
    let status = source.enabled ? t("Enabled") : t("Disabled");
    if (source.last_error) status += " · " + t("Error: {error}", { error: t(source.last_error) });
    if (source.tracker_state) status += " · " + t("Tag reader: {state}", { state: t(source.tracker_state) });
    cell(row, status);
    const actions = cell(row, "");
    actions.append(
      button(t("Refresh"), async () => { await request(`/api/epg/sources/${source.id}/refresh`, "POST", {}); notice(t("The source will be refreshed within a minute.")); await loadEPGSources(); }),
      button(t("Test"), () => testEPGSource(source.id)));
    const edit = button(t("Edit"), () => fillEPGForm(source));
    edit.disabled = source.declared;
    const toggle = button(source.enabled ? t("Disable") : t("Enable"), async () => {
      await request(`/api/epg/sources/${source.id}`, "POST", { kind: source.kind, label: source.label, url: source.url, config: source.config,
        enabled: !source.enabled, priority: source.priority, refresh_seconds: source.refresh_seconds, user_agent: source.user_agent });
      await loadEPGSources();
    });
    toggle.dataset.control = "toggle";
    const remove = button(t("Delete"), () => deleteEPGSource(source));
    remove.disabled = source.declared;
    actions.append(edit, toggle, remove);
    rows.appendChild(row);
  }
  refocus();
}

$("epg-kind").addEventListener("change", () => showEPGKindFields($("epg-kind").value));
$("epg-add-rule").addEventListener("click", () => { try { addEPGRule(); } catch (err) { notice(err.message); } });
$("epg-test").addEventListener("click", () => testEPGSource(0));
$("epg-cancel").addEventListener("click", resetEPGForm);
$("epg-details").addEventListener("toggle", () => { if ($("epg-details").open) loadEPGSources().catch((err) => notice(err.message)); });
$("epg-source-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const body = epgBodyFromForm();
    const editing = $("epg-source-form").dataset.edit;
    if (editing) {
      delete body.station_id;
      await request(`/api/epg/sources/${editing}`, "POST", body);
    } else {
      await request("/api/epg/sources", "POST", body);
    }
    notice(t("The programme source has been saved; it is read within a minute."));
    resetEPGForm();
    await loadEPGSources();
  } catch (err) { notice(err.message); }
});
showEPGKindFields($("epg-kind").value);

$("time-mode").value = timeMode;
$("time-mode").addEventListener("change", () => {
  timeMode = $("time-mode").value;
  try { localStorage.setItem("oasa-time-mode", timeMode); } catch { /* storage unavailable */ }
  syncInputZone();
  renderTimeline(lastTimeline);
  if (authenticated) loadTranscripts().catch((err) => notice(err.message));
});
// ---- Archive management ----

function isAdmin() {
  return Boolean(currentUser && currentUser.role === "admin");
}

// API keywords are translated through these explicit maps.
function opKindLabel(kind) {
  return ({
    "clip-delete": t("Clip deletion"), "day-delete": t("Daily archive deletion"), "range-delete": t("Recordings deleted"),
    "range-reassign": t("Recordings moved to another station"), "range-offload": t("Recordings moved to other storage"),
    "station-rename": t("Station identifier change"), "station-delete": t("Station deletion")
  })[kind] || kind;
}

function opStatusLabel(status) {
  return ({
    awaiting_confirmation: t("awaiting confirmation"), pending: t("waiting"), running: t("running"), failed: t("failed"),
    completed: t("completed"), cancelled: t("cancelled")
  })[status] || status;
}

function opPhaseLabel(phase) {
  return ({
    "": "", maintenance: t("waiting for running work"), stopping: t("waiting for running work"), wait: t("waiting for running work"), segments: t("recordings"), metadata: t("track history"),
    renaming: t("renaming the station folder"),
    "recordings-dir": t("recordings folder renamed"), "daily-dir": t("daily archive folder renamed"), children: t("extra streams deleted"),
    clips: t("clips deleted"), "archive-history": t("upload history recorded"), index: t("index deleted"), files: t("files deleted"),
    local: t("local files deleted"), remote: t("waiting for Archive.org"), queue: t("queueing copies"), upload: t("waiting for copies"),
    free: t("freeing local copies"), done: t("done")
  })[phase] || phase || "";
}

function auditActionLabel(action) {
  return ({
    "clip.rename": t("Clip renamed"), "clip.delete": t("Clip deleted"), "day.delete": t("Daily archive day deleted"),
    "day.retitle": t("Day title changed"), "range.delete": t("Recordings deleted"), "range.reassign": t("Recordings moved to another station"),
    "range.offload": t("Recordings moved to other storage"), "station.rename": t("Station renamed"), "station.delete": t("Station deleted"),
    "storage.move": t("Data directory moved"), "storage.delete_old": t("Old data directory deleted"),
    "retention.delete": t("Retention removal"), "daily.delete_recordings": t("Deleted after daily archiving"),
    "copy.delete_remote": t("Private copy deleted"), "epg.delete_source": t("Programme source deleted"), "backup.prune": t("Old backups removed"),
    "user.add": t("User added"), "user.remove": t("User removed"), "user.credentials": t("Login details changed")
  })[action] || action;
}

function auditOutcomeLabel(outcome) {
  return ({
    requested: t("requested"), confirmed: t("confirmed"), completed: t("completed"), failed: t("failed"), cancelled: t("cancelled"),
    refused: t("refused")
  })[outcome] || outcome;
}

function manageReadUTC(input) {
  const result = OasaTime.toUTC(input.value, "UTC");
  return result.ok ? result.iso : "";
}

function manageSetUTC(input, ms) {
  input.value = Number.isFinite(ms) ? OasaTime.wall(ms, "UTC") : "";
}

let managePreviewKey = "";
let manageTimer = 0;
let auditBefore = null;

function manageBody() {
  const action = $("manage-action").value;
  const body = {
    station_id: Number($("manage-station").value), start: manageReadUTC($("manage-start")), end: manageReadUTC($("manage-end"))
  };
  if (action === "delete") body.include_metadata = $("manage-metadata").checked;
  if (action === "reassign") {
    body.target_station_id = Number($("manage-target").value);
    body.move_metadata = $("manage-metadata").checked;
  }
  if (action === "offload") {
    body.destination = $("manage-destination").value;
    body.free_local = $("manage-free-local").checked;
  }
  return { action, body };
}

function updateManageFields() {
  const action = $("manage-action").value;
  $("manage-target-field").hidden = action !== "reassign";
  $("manage-destination-field").hidden = action !== "offload";
  $("manage-free-local-field").hidden = action !== "offload";
  $("manage-metadata-field").hidden = action === "offload";
  if (JSON.stringify(manageBody()) !== managePreviewKey) $("manage-submit").disabled = true;
}

function describePreview(data, action) {
  const parts = [t("{count} segments ({size}) will be changed.", { count: data.candidates, size: formatBytes(data.candidate_bytes) })];
  if (data.protected) {
    const by = data.protected_by || {};
    parts.push(t("{count} are kept because they are still needed (uploads/copies: {published}, clips: {export}, transcripts: {transcript}, daily archive: {daily}).",
      { count: data.protected, published: by.published || 0, export: by.export || 0, transcript: by.transcript || 0, daily: by.daily || 0 }));
  }
  if (data.partial) parts.push(t("Segments only partly inside the range are kept ({count}).", { count: data.partial }));
  if (data.missing_files) parts.push(t("{count} segments have no file and are kept.", { count: data.missing_files }));
  if ((data.archived_days || []).length) parts.push(t("Archived days that will be out of date: {days}.", { days: data.archived_days.join(", ") }));
  if (action === "reassign" && data.target_overlap) parts.push(t("The target station already has {count} segments in this range.", { count: data.target_overlap }));
  if (data.metadata_rows) parts.push(t("Track history rows in the range: {count}.", { count: data.metadata_rows }));
  if (data.title_logs) parts.push(t("Title logs of finished days in the range: {count}.", { count: data.title_logs }));
  if (data.under_maintenance) parts.push(t("The station is under maintenance."));
  return parts.join(" ");
}

async function previewRange() {
  const { action, body } = manageBody();
  if (!body.start || !body.end) throw new Error(t("Invalid time range"));
  const kind = { delete: "range-delete", reassign: "range-reassign", offload: "range-offload" }[action];
  const data = await request("/api/manage/preview", "POST", { ...body, kind });
  $("manage-preview-result").textContent = describePreview(data, action);
  managePreviewKey = JSON.stringify({ action, body });
  $("manage-submit").disabled = !(data.candidates > 0 || data.title_logs > 0 ||
    (action === "delete" && body.include_metadata && data.metadata_rows > 0));
  $("manage-submit").dataset.count = String(data.candidates);
  $("manage-submit").dataset.size = formatBytes(data.candidate_bytes);
}

async function submitRange(event) {
  event.preventDefault();
  const { action, body } = manageBody();
  if (JSON.stringify({ action, body }) !== managePreviewKey) {
    $("manage-submit").disabled = true;
    throw new Error(t("Preview the range again before starting."));
  }
  const count = $("manage-submit").dataset.count;
  const size = $("manage-submit").dataset.size;
  if (action === "delete" && !confirm(t("{count} segments ({size}) will be deleted permanently. Continue?", { count, size }))) return;
  const password = $("manage-password").value;
  $("manage-password").value = "";
  await request(`/api/manage/ranges/${action}`, "POST", { ...body, password });
  $("manage-submit").disabled = true;
  managePreviewKey = "";
  notice(t("The operation is queued."));
  await loadManagement();
}

function describeOp(op) {
  const p = op.progress || {};
  let text = p.total ? t("{done} of {total}", { done: p.done || 0, total: p.total }) : "";
  if (p.bytes) text += (text ? ", " : "") + formatBytes(p.bytes);
  if (p.protected) text += (text ? ", " : "") + t("{count} kept", { count: p.protected });
  if (p.skipped) text += (text ? ", " : "") + t("{n} skipped", { n: p.skipped });
  return text;
}

async function loadManagement() {
  clearTimeout(manageTimer);
  if (!isAdmin()) return;
  updateOptions($("manage-station"), stationList.map((station) => [String(station.id), station.name]));
  updateOptions($("manage-target"), stationList.map((station) => [String(station.id), station.name]));
  const data = await request("/api/manage/ops?limit=50");
  const destinations = data.offload_configured ? [["", t("Offload storage")]] : [];
  updateOptions($("manage-destination"), destinations);
  const offloadOption = $("manage-action").querySelector('option[value="offload"]');
  if (offloadOption) offloadOption.disabled = !data.offload_configured;
  const rows = $("manage-op-rows");
  const refocus = redrawRows(rows);
  if (refocus) {
    for (const op of data.ops) {
      const row = document.createElement("tr");
      row.dataset.key = op.id;
      cell(row, opKindLabel(op.kind));
      cell(row, op.kind === "clip-delete" || op.kind === "day-delete" ? `${op.station || ""} ${op.target}` : (op.station || op.target || ""));
      let status = opStatusLabel(op.status);
      if (op.phase && op.status !== "completed") status += ` (${opPhaseLabel(op.phase)})`;
      if (op.error) status += `: ${t(op.error)}`;
      cell(row, status);
      cell(row, describeOp(op));
      const actions = cell(row, "");
      if (op.status === "failed") {
        actions.append(button(t("Retry"), async () => {
          await request(`/api/manage/ops/${encodeURIComponent(op.id)}/retry`, "POST", {});
          await loadManagement();
        }));
      }
      if (op.status === "awaiting_confirmation" || op.status === "pending") {
        actions.append(button(t("Cancel"), async () => {
          await request(`/api/manage/ops/${encodeURIComponent(op.id)}/cancel`, "POST", {});
          await loadManagement();
        }));
      }
      rows.appendChild(row);
    }
    refocus();
  }
  if (data.ops.some((op) => op.status === "pending" || op.status === "running")) {
    manageTimer = setTimeout(() => {
      loadManagement().catch(() => {});
      loadStations().catch(() => {});
    }, 3000);
  }
}

async function loadAudit(before) {
  const query = before ? `?limit=100&before=${encodeURIComponent(before)}` : "?limit=100";
  const data = await request("/api/audit" + query);
  const rows = $("audit-rows");
  if (!before) rows.replaceChildren();
  for (const entry of data.entries) {
    const row = document.createElement("tr");
    cell(row, String(entry.at).slice(0, 19).replace("T", " "));
    cell(row, entry.actor_kind === "system" ? t("system") : `${entry.actor} (${entry.actor_kind})`);
    cell(row, auditActionLabel(entry.action));
    cell(row, `${entry.object_kind} ${entry.object_id}`);
    cell(row, auditOutcomeLabel(entry.outcome));
    const details = cell(row, "");
    details.className = "audit-details";
    details.textContent = JSON.stringify(entry.details || {});
    rows.appendChild(row);
  }
  auditBefore = data.next_before;
  $("audit-more").hidden = !auditBefore;
}

// renameDialog asks for new names in #rename-dialog. opts.fields maps
// title, filename, name and slug to their current values; it resolves to
// the edited values or null.
function renameDialog(opts) {
  const dialog = $("rename-dialog");
  const fields = ["title", "filename", "name", "slug"];
  if (!dialog || typeof dialog.showModal !== "function") {
    const out = {};
    for (const field of fields) {
      if (!(field in opts.fields)) continue;
      const value = prompt(t("New value"), opts.fields[field]);
      if (value === null) return Promise.resolve(null);
      out[field] = value;
    }
    return Promise.resolve(out);
  }
  for (const field of fields) {
    $(`rename-${field}-field`).hidden = !(field in opts.fields);
    $(`rename-${field}`).value = opts.fields[field] || "";
  }
  $("rename-note").textContent = opts.note || "";
  return new Promise((resolve) => {
    dialog.onclose = () => {
      if (dialog.returnValue !== "ok") return resolve(null);
      const out = {};
      for (const field of fields) if (field in opts.fields) out[field] = $(`rename-${field}`).value.trim();
      resolve(out);
    };
    dialog.returnValue = "";
    dialog.showModal();
  });
}

async function renameClip(job) {
  const answer = await renameDialog({ fields: { title: job.title || "", filename: job.output_filename || "" } });
  if (!answer) return;
  const body = { title: answer.title };
  if (answer.filename) body.filename = answer.filename;
  await request(`/api/exports/${encodeURIComponent(job.id)}/rename`, "POST", body);
  notice(t("Saved."));
  await loadClips();
}

async function deleteClip(job) {
  const answer = await confirmDestructive({ message: t("The clip, its file and its share links will be deleted. Copies published on Archive.org stay public."),
    password: "always", okLabel: t("Delete") });
  if (!answer) return;
  const result = await request(`/api/exports/${encodeURIComponent(job.id)}/delete`, "POST", { password: answer.password });
  deletedClips.add(job.id);
  notice(result.status === "deleted" ? t("The clip was deleted.") : t("The operation is queued."));
  await Promise.all([loadClips(), loadManagement()]);
}

async function renameDay(day) {
  const answer = await renameDialog({ fields: { title: day.title_override ? day.title : "" },
    note: t("If the day is on Archive.org, its item title is updated there too.") + " " + t("Leave it empty to use the generated title.") });
  if (!answer) return;
  await request(`/api/daily-archive/days/${day.station_id}/${day.day}/rename`, "POST", { title: answer.title });
  notice(t("Saved."));
  await loadDaily();
}

async function deleteDay(day, remoteEnabled) {
  const remote = Boolean(remoteEnabled && day.remote_deletable);
  const answer = await confirmDestructive({
    message: t("The local files of {day} ({station}) will be deleted.", { day: day.day, station: day.station }) +
      (day.uploaded ? " " + t("Copies on Archive.org stay public unless you also delete them.") : ""),
    extra: remote ? t("Also delete the public copy on Archive.org (the item page remains)") : "",
    password: "always", okLabel: t("Delete") });
  if (!answer) return;
  const result = await request(`/api/daily-archive/days/${day.station_id}/${day.day}/delete`, "POST",
    { password: answer.password, local: true, remote: answer.extra, confirm_remote: answer.extra });
  notice(result.status === "deleted" ? t("The day's files were deleted.") : t("The operation is queued."));
  await Promise.all([loadDaily(), loadManagement()]);
}

async function renameStation(station) {
  const answer = await renameDialog({ fields: { name: station.name, slug: station.slug },
    note: t("Changing the identifier stops recording for a moment, renames the station folder and restarts it.") });
  if (!answer) return;
  const result = await request(`/api/stations/${station.id}/rename`, "POST", { name: answer.name, slug: answer.slug });
  notice(result.op_id ? t("The identifier change is queued.") : t("Saved."));
  await Promise.all([loadStations(), loadManagement()]);
}

async function deleteStation(station) {
  const preview = await request("/api/manage/preview", "POST", { kind: "station-delete", station_id: station.id });
  const streams = preview.extra_streams || [];
  let message = t("Delete {name} with {segments} recordings ({size}), {clips} clips, {days} daily archive days and {metadata} track history rows? This cannot be undone.",
    { name: preview.name, segments: preview.segments, size: formatBytes(preview.segment_bytes), clips: preview.clips, days: preview.daily_days,
      metadata: preview.metadata_rows });
  if ([preview, ...streams].some((s) => s.published_segments || s.remote_copies || s.offloaded_segments)) {
    message += " " + t("Copies on Archive.org and in private storage are kept.");
  }
  if (streams.length) message += " " + t("Extra streams: {list}.", { list: streams.map((s) =>
    t("{name} with {segments} recordings ({size}), {clips} clips, {days} daily archive days and {metadata} track history rows",
      { name: s.name, segments: s.segments, size: formatBytes(s.segment_bytes), clips: s.clips, days: s.daily_days, metadata: s.metadata_rows })
  ).join("; ") });
  const answer = await confirmDestructive({ message, typed: preview.slug, typedLabel: t("Type the station identifier to confirm"),
    extra: streams.length ? t("Also delete its extra streams") : "", password: "always", okLabel: t("Delete") });
  if (!answer) return;
  await request(`/api/stations/${station.id}/delete`, "POST", { password: answer.password, confirm_slug: preview.slug,
    include_streams: Boolean(answer.extra) });
  notice(t("The station deletion is queued."));
  await Promise.all([loadStations(), loadManagement()]);
}

for (const id of ["manage-action", "manage-station", "manage-start", "manage-end", "manage-target", "manage-destination", "manage-metadata", "manage-free-local"]) {
  $(id).addEventListener("change", updateManageFields);
  $(id).addEventListener("input", updateManageFields);
}
$("manage-preview").addEventListener("click", () => { previewRange().catch((err) => notice(err.message)); });
$("manage-form").addEventListener("submit", (event) => { submitRange(event).catch((err) => notice(err.message)); });
$("audit-details").addEventListener("toggle", () => { if ($("audit-details").open) loadAudit(null).catch((err) => notice(err.message)); });
$("audit-more").addEventListener("click", () => { loadAudit(auditBefore).catch((err) => notice(err.message)); });
$("manage-from-timeline").addEventListener("click", () => {
  $("manage-station").value = $("station-select").value;
  const selection = timelineSelection();
  if (selection) {
    manageSetUTC($("manage-start"), selection.start);
    manageSetUTC($("manage-end"), selection.end);
  } else {
    const day = Date.parse($("day").value + "T00:00:00Z");
    manageSetUTC($("manage-start"), day);
    manageSetUTC($("manage-end"), day + 24 * 3600 * 1000);
  }
  updateManageFields();
  showPage("setup", "manage");
  $("manage-preview").focus();
});
updateManageFields();

updateZoneHints();
$("day").value = new Date().toISOString().slice(0, 10);
// The other scripts are loaded by then.
const pageReady = new Promise((resolve) => { document.addEventListener("DOMContentLoaded", resolve, { once: true }); });
Promise.all([loadLanguage(), pageReady]).then(() => { initTimeline(); return request("/api/auth/me"); }).then((data) => {
  authenticated = true;
  $("login-section").hidden = true;
  $("app").hidden = false;
  $("identity").textContent = t("Logged in: {identifier}", { identifier: data.user.identifier });
  currentUser = data.user;
  showSettingsFor(data.user);
  openPages();
  return refresh().then(applyStationLink);
}).catch((err) => { if (err.message !== t("Login required")) notice(err.message); });
// A tab nobody sees does not poll; it catches up when it is shown again.
// While the worker restarts, nobody answers.
setInterval(() => { if (document.visibilityState === "visible" && !settingsApplying) refresh(); }, 10000);
document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") refresh(); });

// Channels of a multi-channel directory (onlinestream.live): the channel
// number and label, the directory's own format, sample rate and listeners,
// so a station's SQ, HQ, LQ and Hi-Fi channels can be compared side by side.
function describeChannel(c) {
  const d = c.directory;
  const parts = [d.label ? `#${d.channel} ${d.label}` : `#${d.channel}`];
  if (!c.codec && c.directory_codec) parts.push(`${c.directory_codec} ${t("(per directory)")}`);
  if (!c.sample_rate && d.sample_rate) parts.push(`${d.sample_rate / 1000} kHz ${t("(per directory)")}`);
  if (d.genre) parts.push(d.genre);
  if (d.listeners != null) {
    parts.push(d.listener_peak != null ? t("{n} listeners (peak {peak})", { n: d.listeners, peak: d.listener_peak }) : t("{n} listeners", { n: d.listeners }));
  }
  return parts;
}

// Work pools and rate limits of the capacity panel (threads-and-rate-limits).
// The names are built on use, so they follow the loaded language.
function poolName(name) {
  return ({
    exports: t("Exports and clips"), renders: t("Daily archive renders"), index: t("Segment indexing"),
    finder: t("Stream finder searches"), epg: t("Programme guide fetches"), observer: t("Icecast observer fetches"),
    transcribe: t("Transcription jobs"), llm: t("Language model jobs"),
  })[name];
}
function limitName(name) {
  return ({
    login: t("Failed logins per IP address"), api: t("API requests per session"), download: t("Downloads per session"),
    download_parallel: t("Downloads at once per user"), download_bandwidth: t("Bandwidth per download"),
    share: t("Shared links per IP address"), telegram_commands: t("Telegram commands per user"),
    scrape: t("Requests per web host"), telegram_send: t("Telegram sends"), upload_bandwidth: t("Upload bandwidth per destination"),
    usage_caps: t("Held by data and storage caps"),
  })[name];
}
const limitUnits = { "failures/min": "/min", "requests/min": "/min", "commands/min": "/min", "messages/s": "/s", "kbit/s": " kbit/s", downloads: "" };

function renderLimits(data) {
  const pools = $("capacity-pools");
  pools.replaceChildren();
  for (const pool of data.pools || []) {
    const row = document.createElement("tr");
    const upload = pool.name.startsWith("upload:") ? t("Uploads to {destination}", { destination: pool.name.slice(7) }) : "";
    cell(row, poolName(pool.name) || upload || pool.name);
    cell(row, pool.busy);
    cell(row, pool.queued);
    cell(row, pool.size ? pool.size : t("no limit"));
    pools.appendChild(row);
  }
  const limits = $("capacity-limits");
  limits.replaceChildren();
  for (const limit of (data.limits && data.limits.rates) || []) {
    const row = document.createElement("tr");
    cell(row, limitName(limit.name) || limit.name);
    cell(row, limit.name === "usage_caps" ? t("see Data and storage") : limit.rate ? `${limit.rate}${limitUnits[limit.unit] ?? ""}` : t("off"));
    cell(row, limit.keys || "–");
    cell(row, limit.limited_last_hour);
    limits.appendChild(row);
  }
}
