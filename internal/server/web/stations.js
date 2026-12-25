"use strict";
// The station list with its day bars, and the station panel, where every
// source of a station (its main stream and its extra streams) has its own
// settings. Runs after app.js and pages.js and uses their helpers.

// ---- Day bars ----

let coverageData = null;
let coverageRead = 0;

// localDay is the day of ms in the browser's time zone, as [start, end).
function localDay(ms) {
  const d = new Date(ms);
  return [new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime(), new Date(d.getFullYear(), d.getMonth(), d.getDate() + 1).getTime()];
}

// loadCoverage reads what was recorded today, at most once a minute unless
// something was just changed.
async function loadCoverage(now) {
  const [from, to] = localDay(Date.now());
  if (!now && coverageData && coverageData.from === from && Date.now() - coverageRead < 60000) return;
  const params = new URLSearchParams({ from: new Date(from).toISOString(), to: new Date(to).toISOString() });
  const data = await request(`/api/coverage?${params}`);
  coverageRead = Date.now();
  coverageData = { ...data, stations: new Map(data.stations.map((item) => [item.station_id, item])) };
  drawStrips();
}

// pendingSince is where the part that is being recorded, and is not a
// finished file yet, begins.
function pendingSince(station, recorded, now) {
  const last = recorded.length ? recorded[recorded.length - 1][1] : 0;
  const started = station.source && Date.parse(station.source.probed_at);
  const recent = now - 2 * station.segment_minutes * 60000;
  return Math.max(last, Number.isFinite(started) && started > recent ? started : recent, coverageData.from);
}

function stripPart(strip, className, start, end) {
  const { from, to } = coverageData;
  const part = document.createElement("i");
  if (className) part.className = className;
  part.style.left = `${(start - from) / (to - from) * 100}%`;
  if (end !== undefined) part.style.width = `${(Math.min(end, to) - start) / (to - from) * 100}%`;
  strip.appendChild(part);
}

function drawStrip(strip, station) {
  strip.replaceChildren();
  if (!coverageData) return;
  const item = coverageData.stations.get(station.id) || { recorded: [], titles: [] };
  const now = Math.min(Date.now(), coverageData.to);
  for (const [start, end] of item.titles) stripPart(strip, "titles", start, end);
  for (const [start, end] of item.recorded) stripPart(strip, "", start, end);
  let seconds = item.recorded.reduce((sum, [start, end]) => sum + (end - start) / 1000, 0);
  if (station.recorder_state === "recording" && station.capture !== "metadata") {
    const since = pendingSince(station, item.recorded, now);
    if (since < now) { stripPart(strip, "pending", since, now); seconds += (now - since) / 1000; }
  }
  stripPart(strip, "now", now);
  const label = seconds >= 60 ? t("Listen to {name}: {length} recorded today", { name: station.name, length: formatDuration(seconds) })
    : t("{name}: nothing recorded today", { name: station.name });
  strip.setAttribute("aria-label", label);
  strip.title = label;
}

function drawStrips() {
  for (const strip of document.querySelectorAll("#station-rows .strip")) {
    const station = stationList.find((other) => String(other.id) === strip.dataset.station);
    if (station) drawStrip(strip, station);
  }
}

// openStation shows a station's recordings on the Listen page, at ms when
// given, and plays from there when that moment was recorded.
async function openStation(station, ms) {
  showPage("listen");
  const select = $("station-select");
  if (select.value !== String(station.id)) {
    select.value = String(station.id);
    select.dispatchEvent(new Event("change"));
  }
  const at = Number.isFinite(ms) ? ms : Date.now();
  $("day").value = new Date(at).toISOString().slice(0, 10);
  await loadTimeline();
  if (!Number.isFinite(ms)) return;
  setInstantInput($("play-time"), ms);
  if (timeline) timeline.setCursor(ms);
  if (lastTimeline && (lastTimeline.bands || []).some((band) => Date.parse(band.start) <= ms && ms < Date.parse(band.end))) await playFrom(ms);
}

// ---- Station list ----

let stationFilter = "all";

const stationForms = { opus: "Opus", mp3: "MP3", aac: "AAC", flac: "FLAC" };

// savedAs names the format a source is saved in, from its settings.
function savedAs(station) {
  if (station.profile !== "legacy" && station.profile !== "copy") return (profileOptions().find(([value]) => value === station.profile) || ["", station.profile])[1];
  if (station.profile === "copy" || station.mode !== "transcode") {
    const codec = station.source && station.source.decision === "copy" ? codecName(station.source.codec, station.source.profile) : "";
    return codec ? t("the original ({codec})", { codec }) : t("the original");
  }
  const name = stationForms[station.transcode_codec] || station.transcode_codec;
  return station.transcode_codec === "flac" ? name : `${name} ${parseInt(station.bitrate, 10)} kbit/s`;
}

// stationState is "audio" (recording), "titles", "busy" (connecting, waiting
// or in maintenance) or "off".
function stationState(station) {
  if (station.maintenance_op) return "busy";
  if (!station.is_running) return "off";
  if (station.recorder_state === "recording") return "audio";
  return station.recorder_state === "tracking" ? "titles" : "busy";
}

function savesAudio(station) { return Boolean(station.is_running) && station.capture !== "metadata"; }

function stateText(station) {
  if (station.maintenance_op) return t("Maintenance: {phase}", { phase: opPhaseLabel(station.maintenance_phase) });
  switch (stationState(station)) {
    case "audio": return t("Saving {format}, {minutes}-minute files", { format: savedAs(station), minutes: station.segment_minutes });
    case "titles": return t("Only song titles are collected");
    case "off": return t("Stopped");
    default: return t(station.recorder_state || "unknown");
  }
}

// settingsOf is the request body that saves a station as it is.
function settingsOf(station) {
  return { name: station.name, slug: station.slug, stream_url: station.stream_url, description: station.description, mode: station.mode,
    transcode_codec: station.transcode_codec, bitrate: station.bitrate, segment_minutes: station.segment_minutes,
    auto_start: station.auto_start, retention_days: station.retention_days };
}

async function switchRecording(station, on) {
  if (on && station.capture === "metadata") {
    await request(`/api/stations/${station.id}/settings`, "POST", { ...settingsOf(station), capture: "audio" });
    await request(`/api/stations/${station.id}/${station.is_running ? "restart" : "start"}`, "POST", {});
  } else {
    await request(`/api/stations/${station.id}/${on ? "start" : "stop"}`, "POST", {});
  }
  notice(on ? t("Recording of {name} is starting.", { name: station.name }) : t("Recording of {name} is stopping.", { name: station.name }));
  await loadStations();
}

function icon(name) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", "i");
  svg.setAttribute("aria-hidden", "true");
  const use = document.createElementNS(ns, "use");
  use.setAttribute("href", `#i-${name}`);
  svg.appendChild(use);
  return svg;
}

function element(tag, className, text) {
  const el = document.createElement(tag);
  if (className) el.className = className;
  if (text !== undefined) el.textContent = text;
  return el;
}

// stationFacts are the details of a source that the list has no room for.
function stationFacts(station) {
  const facts = [];
  const where = [placeText(station.location), station.timezone].filter(Boolean).join(" · ");
  if (where) facts.push(where);
  if (station.source && station.source.codec) facts.push(t("Source: {source}", { source: describeSource(station.source) }));
  if (station.metadata_source) facts.push(station.metadata_source === "icy" ? t("titles from ICY") : station.metadata_source === "hls" ? t("titles from HLS tags") : t("titles from in-stream tags (audio discarded)"));
  if (station.user_agent) facts.push(t("Custom User-Agent"));
  if (station.declared) facts.push(t("Declared in OASA_STATIONS"));
  return facts;
}

function stationMenu(station) {
  const menu = element("details", "menu");
  const summary = element("summary", "", "⋯");
  summary.setAttribute("aria-label", t("More for {name}", { name: station.name }));
  const box = element("div");
  const add = (text, fn) => { const el = button(text, fn); box.appendChild(el); return el; };
  add(t("Edit"), () => openStationPanel(station.id));
  if (station.stream_url) box.appendChild(copyStreamButton(station));
  if (station.capture === "metadata") {
    add(station.is_running ? t("Stop collecting titles") : t("Start collecting titles"), async () => {
      await request(`/api/stations/${station.id}/${station.is_running ? "stop" : "start"}`, "POST", {});
      notice(t("Action accepted."));
      await loadStations();
    });
  }
  if (isAdmin()) {
    const rename = add(t("Rename"), () => renameStation(station));
    if (station.declared) rename.title = t("Declared in OASA_STATIONS; change it there");
    rename.disabled = station.declared || Boolean(station.maintenance_op);
    const remove = add(t("Delete"), () => deleteStation(station));
    remove.className = "danger";
    remove.disabled = Boolean(station.maintenance_op);
  }
  const facts = stationFacts(station);
  if (facts.length) {
    const info = element("p", "menu-info", facts.join(" · "));
    info.setAttribute("translate", "no");
    box.appendChild(info);
  }
  // A chosen action closes the menu; the address stays open for its answer.
  box.addEventListener("click", (event) => {
    const chosen = event.target.closest("button");
    if (chosen && chosen.dataset.control !== "copy") menu.open = false;
  });
  menu.append(summary, box);
  return menu;
}

function stationRow(station) {
  const row = document.createElement("tr");
  row.dataset.key = String(station.id);
  row.dataset.state = stationState(station);
  if (station.parent_id) row.className = "extra-stream";
  const first = cell(row, "");
  first.appendChild(element("div", "station-name")).appendChild(element("span", "", station.parent_id ? station.stream_label || station.name : station.name));
  const track = station.current_track && station.current_track.raw_text;
  const now = track || (station.metadata_error ? t("Not available: {error}", { error: t(station.metadata_error) }) : station.is_running ? t("No song title") : "");
  first.appendChild(element("div", "station-now", now)).title = now;
  const middle = cell(row, "");
  const strip = element("button", "strip");
  strip.type = "button";
  strip.dataset.station = String(station.id);
  strip.dataset.control = "strip";
  strip.addEventListener("click", (event) => {
    const box = strip.getBoundingClientRect();
    // Enter and Space have no position: the day opens without playing.
    const share = event.detail ? (event.clientX - box.left) / box.width : NaN;
    const ms = coverageData && share >= 0 ? coverageData.from + share * (coverageData.to - coverageData.from) : NaN;
    openStation(station, ms).catch((err) => notice(err.message));
  });
  drawStrip(strip, station);
  const meta = element("div", "strip-meta");
  const state = meta.appendChild(element("span", "", stateText(station)));
  for (const problem of [station.recorder_error, station.recovery_error]) if (problem) state.append(" ", element("span", "bad", t(problem)));
  const badge = uploadBadgeText(station.uploads);
  if (badge) meta.appendChild(element("span", "", "↑ " + badge));
  middle.append(strip, meta);
  const actions = cell(row, "").appendChild(element("div", "acts"));
  const listen = button("", () => openStation(station));
  listen.className = "icon-button";
  listen.dataset.control = "listen";
  listen.setAttribute("aria-label", t("Listen to {name}", { name: station.name }));
  listen.title = t("Listen");
  listen.appendChild(icon("ear"));
  const saving = savesAudio(station);
  const toggle = button(saving ? t("Stop") : t("Record"), () => switchRecording(station, !saving));
  toggle.className = saving ? "toggle stop" : "toggle main";
  toggle.dataset.control = "toggle";
  toggle.setAttribute("aria-label", saving ? t("Stop recording {name}", { name: station.name }) : t("Record {name}", { name: station.name }));
  toggle.disabled = Boolean(station.maintenance_op);
  actions.append(listen, toggle, stationMenu(station));
  return row;
}

function groupRow(key, title, hint) {
  const row = element("tr", "group");
  row.dataset.key = key;
  const head = element("th", "", title);
  head.colSpan = 3;
  head.scope = "colgroup";
  head.appendChild(element("small", "", hint));
  row.appendChild(head);
  return row;
}

// stationGroups are the main stations that save audio, with an extra stream or
// by themselves, and the others.
function stationGroups() {
  const main = stationList.filter((station) => !station.parent_id || !stationList.some((other) => other.id === station.parent_id));
  const audio = main.filter((station) => savesAudio(station) || stationList.some((other) => other.parent_id === station.id && savesAudio(other)));
  return { audio, rest: main.filter((station) => !audio.includes(station)) };
}

// drawTotals is the line above the list; it also has the free storage.
function drawTotals() {
  const { audio, rest } = stationGroups();
  const totals = $("station-totals");
  totals.replaceChildren(element("strong", "", t("{n} recording audio", { n: audio.length })), element("span", "", t("{n} not saving audio", { n: rest.length })));
  if (healthData && healthData.storage_status !== "unknown") {
    const left = typeof healthData.storage_hours_left === "number" ? Math.floor(healthData.storage_hours_left / 24) : 0;
    const free = formatBytes(healthData.storage_free_bytes);
    totals.appendChild(element("span", "", left >= 2 ? t("{free} free, enough for about {n} days", { free, n: left }) : t("{free} free", { free })));
  }
}

function renderStations() {
  const { audio, rest } = stationGroups();
  drawTotals();
  $("station-empty").hidden = stationList.length > 0;
  $("station-table").hidden = stationList.length === 0;
  $("station-filter").hidden = stationList.length < 2;
  for (const chip of $("station-filter").children) chip.setAttribute("aria-pressed", String(chip.dataset.filter === stationFilter));
  const rows = $("station-rows");
  // An open menu stays open; the next poll draws the list again.
  if (rows.querySelector("details.menu[open]")) return;
  const refocus = redrawRows(rows);
  if (!refocus) return;
  const add = (group) => {
    for (const station of groupStreams(stationList.filter((item) => group.includes(item) || group.some((parent) => parent.id === item.parent_id)))) rows.appendChild(stationRow(station));
  };
  if (audio.length && stationFilter !== "rest") {
    rows.appendChild(groupRow("group-audio", t("Recording audio"), t("The filled part of a bar is what you have from today. Click it to listen.")));
    add(audio);
  }
  if (rest.length && stationFilter !== "audio") {
    rows.appendChild(groupRow("group-rest", t("Not saving audio"), t("Press Record to save the sound.")));
    add(rest);
  }
  refocus();
  loadCoverage().catch((err) => notice(err.message));
}

for (const chip of $("station-filter").children) {
  chip.addEventListener("click", () => { stationFilter = chip.dataset.filter; renderStations(); });
}
for (const hour of [0, 6, 12, 18, 24]) $("day-hours").appendChild(element("span", "", `${String(hour).padStart(2, "0")}:00`));
document.addEventListener("click", (event) => {
  for (const menu of document.querySelectorAll("details.menu[open]")) if (!menu.contains(event.target)) menu.open = false;
});
document.addEventListener("keydown", (event) => {
  if (event.key !== "Escape") return;
  for (const menu of document.querySelectorAll("details.menu[open]")) { menu.open = false; menu.querySelector("summary").focus(); }
});

// ---- Station panel ----

// panel.sources are the main stream first, then the extra streams: {id (null
// until saved), saved and draft (the values of the form)}. panel.tab is an
// index of sources or "details".
let panel = null;

const ratedFormats = ["opus", "mp3", "aac"];
const mp3Steps = { high: [32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320], low: [16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160] };

function newSource() {
  return { name: "", slug: "", stream_url: "", description: "", format: "original", profile: "efficient", bitrate: "96", rate_mode: "", channels: "", sample_rate: "0",
    effort: "", segment_minutes: String(stationDefaults.segment_minutes), retention_days: String(stationDefaults.retention_days), retention_enabled: false, title_order: "artist-title", metadata_log: "timestamps", title_ignore: "",
    user_agent: "", timezone: "", location: "", country: "", latitude: "", longitude: "", auto_start: false, label: "", source_slug: "" };
}

function sourceValues(station) {
  const place = station.location || {};
  const sound = station.sound || {};
  const own = station.profile === "legacy" || station.profile === "copy";
  const format = station.capture === "metadata" ? "titles" : !own ? "automatic" : station.profile === "copy" || station.mode !== "transcode" ? "original" : station.transcode_codec;
  return { ...newSource(), name: station.name, slug: station.slug, stream_url: station.stream_url, description: station.description, format,
    profile: own ? "efficient" : station.profile, bitrate: String(parseInt(station.bitrate, 10) || 96),
    rate_mode: format === "opus" || format === "mp3" ? sound.rate_mode || "" : "", channels: sound.channels || "", sample_rate: String(sound.sample_rate || 0), effort: sound.effort || "",
    segment_minutes: String(station.segment_minutes), retention_days: String(station.retention_days), retention_enabled: Boolean(station.retention_enabled),
    title_order: station.title_order || "artist-title", metadata_log: station.metadata_log || "timestamps", title_ignore: (station.title_ignore || []).join("\n"),
    user_agent: station.user_agent || "", timezone: !station.timezone || station.timezone === "UTC" ? "" : station.timezone,
    location: place.name || "", country: place.country || "", latitude: place.lat == null ? "" : String(place.lat), longitude: place.lon == null ? "" : String(place.lon),
    auto_start: Boolean(station.auto_start), label: station.stream_label || "" };
}

function rateLimits(v) {
  if (v.format === "mp3") return Number(v.sample_rate) > 0 && Number(v.sample_rate) < 32000 ? [16, 160] : [32, 320];
  return v.format === "opus" && v.channels === "mono" ? [16, 256] : [16, 512];
}

// ownRateMode is the encoder's own type: variable for Opus, constant for MP3.
function ownRateMode(format) { return format === "opus" ? "vbr" : "cbr"; }

function rateMode(v) { return v.rate_mode || ownRateMode(v.format); }

function goodRate(v) {
  const [low, high] = rateLimits(v);
  return /^\d{1,4}$/.test(v.bitrate.trim()) && Number(v.bitrate) >= low && Number(v.bitrate) <= high;
}

function sizeText(kbit) {
  const number = (value, digits) => value.toLocaleString(locale, { minimumFractionDigits: digits, maximumFractionDigits: digits });
  return t("About {hour} MB an hour, {day} GB a day.", { hour: number(kbit * 0.45, 0), day: number(kbit * 0.0108, 1) });
}

// estimateText says how much space a source needs with these settings.
function estimateText(v, station) {
  switch (v.format) {
    case "titles": return t("No sound is saved, only the song titles.");
    case "flac": return t("FLAC of a lossy stream is several times larger than the original and adds no quality.");
    case "original": {
      const rate = station && station.source && station.source.bit_rate;
      return t("Saved exactly as the station sends it.") + (rate ? " " + sizeText(rate / 1000) : "");
    }
    case "automatic": return t("OASA chooses the format from what the station sends.");
  }
  if (!goodRate(v)) { const [low, high] = rateLimits(v); return t("Type a number from {low} to {high}.", { low, high }); }
  const rate = Number(v.bitrate);
  if (v.format === "mp3" && rateMode(v) === "cbr") {
    const steps = mp3Steps[Number(v.sample_rate) > 0 && Number(v.sample_rate) < 32000 ? "low" : "high"];
    const step = steps.reduce((best, other) => (Math.abs(other - rate) < Math.abs(best - rate) ? other : best));
    if (step !== rate) return sizeText(step) + " " + t("MP3 has fixed steps, so {rate} becomes {step}.", { rate, step });
  }
  return sizeText(rate);
}

function readPanel() {
  const form = $("station-form");
  const values = { ...panel.sources[panel.tab === "details" ? 0 : panel.tab].draft };
  for (const key of Object.keys(values)) {
    const field = form.elements[key];
    if (!field) continue;
    values[key] = field.type === "checkbox" ? field.checked : field.value;
  }
  // The encoder's own type is stored as "no choice".
  if ((values.format !== "opus" && values.format !== "mp3") || values.rate_mode === ownRateMode(values.format)) values.rate_mode = "";
  return values;
}

function keepDraft() { panel.sources[panel.tab === "details" ? 0 : panel.tab].draft = readPanel(); }

function sourceChanged(source) { return !source.saved || JSON.stringify(source.saved) !== JSON.stringify(source.draft); }

function panelChanged() { return panel.sources.some((source) => (source.saved ? sourceChanged(source) : JSON.stringify(source.draft) !== source.blank)); }

function sourceLabel(source, index) {
  if (index === 0) return t("Main stream");
  return source.draft.label || t("New source");
}

function drawSourceTabs() {
  const tabs = $("source-tabs");
  const focused = tabs.contains(document.activeElement) ? document.activeElement.dataset.tab : null;
  tabs.replaceChildren();
  const add = (tab, text, changed) => {
    const el = button(text, () => selectTab(tab));
    el.dataset.tab = String(tab);
    el.setAttribute("aria-current", String(tab === panel.tab));
    if (changed) { el.classList.add("changed"); el.title = t("Not saved yet"); }
    tabs.appendChild(el);
  };
  panel.sources.forEach((source, index) => add(index, sourceLabel(source, index), index > 0 && !source.saved || Boolean(source.saved) && sourceChanged(source)));
  add("details", t("Station details"), false);
  const more = button(t("Add source"), () => addSource());
  more.prepend(icon("plus"));
  more.dataset.tab = "add";
  tabs.appendChild(more);
  if (focused !== null) for (const el of tabs.children) if (el.dataset.tab === focused) el.focus();
}

function drawSoundFields() {
  const v = readPanel();
  const source = panel.sources[panel.tab === "details" ? 0 : panel.tab];
  const rated = ratedFormats.includes(v.format);
  $("station-profile-field").hidden = v.format !== "automatic";
  $("station-bitrate-field").hidden = !rated;
  $("station-sound-fields").hidden = !rated && v.format !== "flac";
  const modes = v.format === "opus" || v.format === "mp3";
  $("station-rate-mode-field").hidden = !modes;
  if (modes) $("station-rate-mode").value = rateMode(v);
  $("station-sample-rate-field").hidden = v.format === "opus";
  $("station-effort-field").hidden = v.format === "aac";
  if (rated) {
    const [low, high] = rateLimits(v);
    $("station-bitrate").min = low;
    $("station-bitrate").max = high;
    $("station-bitrate-range").textContent = t("kbit/s, any number from {low} to {high}", { low, high });
    $("station-bitrate").setAttribute("aria-invalid", String(!goodRate(v)));
    const picks = (v.format === "mp3" ? [64, 128, 192, 256, 320] : [32, 64, 96, 128, 192]).filter((rate) => rate >= low && rate <= high);
    const box = $("station-bitrate-picks");
    if (box.dataset.rates !== picks.join()) {
      box.dataset.rates = picks.join();
      box.replaceChildren(...picks.map((rate) => button(String(rate), () => { $("station-bitrate").value = rate; drawSoundFields(); })));
    }
    for (const pick of box.children) pick.setAttribute("aria-pressed", String(pick.textContent === v.bitrate.trim()));
  }
  const estimate = estimateText(v, stationList.find((station) => station.id === source.id));
  if ($("station-estimate").textContent !== estimate) $("station-estimate").textContent = estimate;
  $("station-estimate").classList.toggle("bad", rated && !goodRate(v));
  updateStationPassword(source);
}

// updateStationPassword shows the password field when the change widens
// automatic deletion: retention newly turned on, or the retention period
// shortened while it is on. The server asks for the password only when the
// operator has enabled deletion.
function updateStationPassword(source) {
  const enabled = $("retention-enabled").checked;
  const lowered = Boolean(source.saved) && Number($("retention-days").value) < Number(source.saved.retention_days);
  const widened = enabled && (!source.saved || !source.saved.retention_enabled || lowered);
  $("station-password-field").hidden = !widened;
  if (!widened) $("station-password").value = "";
}

// showSource fills the form with the selected tab's values and shows the
// fields that belong to it.
function showSource() {
  const form = $("station-form");
  const details = panel.tab === "details";
  const source = panel.sources[details ? 0 : panel.tab];
  const fresh = !panel.sources[0].id;
  const extra = !details && panel.tab > 0;
  for (const [key, value] of Object.entries(source.draft)) {
    const field = form.elements[key];
    if (!field) continue;
    if (field.type === "checkbox") field.checked = value; else field.value = value;
  }
  $("station-password").value = "";
  $("source-name-group").hidden = !extra || Boolean(source.id);
  $("name-group").hidden = !(details || (fresh && !extra) || (extra && source.id));
  $("station-slug-field").hidden = extra;
  form.elements.slug.readOnly = Boolean(source.id);
  for (const id of ["address-group", "sound-group", "files-group", "connection-group"]) $(id).hidden = details;
  $("titles-group").hidden = details || (extra && !source.id);
  $("station-details").hidden = !details;
  const station = stationList.find((other) => other.id === source.id);
  $("station-declared-note").hidden = !(station && station.declared);
  $("station-dialog-heading").textContent = panel.sources[0].draft.name || t("Add station");
  const running = panel.sources.some((item) => { const other = item.id && stationList.find((s) => s.id === item.id); return other && other.is_running; });
  $("station-save-use").hidden = !fresh && !running;
  $("station-save-use").textContent = fresh ? t("Save and record") : t("Save and use now");
  $("station-save").classList.toggle("main", !fresh && !running);
  drawSoundFields();
  drawSourceTabs();
}

function selectTab(tab) {
  keepDraft();
  panel.tab = tab;
  $("station-message").textContent = "";
  showSource();
  $("station-dialog").scrollTop = 0;
}

// addSource opens a tab for a new extra stream, with the main stream's
// recording settings as a start.
function addSource(values) {
  keepDraft();
  const main = panel.sources[0].draft;
  const draft = { ...newSource(), format: main.format, profile: main.profile, bitrate: main.bitrate, rate_mode: main.rate_mode, channels: main.channels,
    sample_rate: main.sample_rate, effort: main.effort, segment_minutes: main.segment_minutes, retention_days: main.retention_days, ...values };
  panel.sources.push({ id: null, saved: null, draft, blank: values ? "" : JSON.stringify(draft) });
  panel.tab = panel.sources.length - 1;
  $("station-message").textContent = "";
  showSource();
  $("station-dialog").scrollTop = 0;
  $("source-label").focus();
}

// openStationPanel opens the panel for a station or an extra stream of it, or,
// without an ID, for a new station with the given values.
function openStationPanel(id, values) {
  const chosen = id && stationList.find((station) => station.id === id);
  const main = chosen && chosen.parent_id ? stationList.find((station) => station.id === chosen.parent_id) || chosen : chosen;
  updateOptions($("station-profile"), profileOptions().filter(([value]) => value !== "legacy" && value !== "copy"));
  const source = (station) => ({ id: station.id, saved: sourceValues(station), draft: sourceValues(station) });
  if (main) {
    panel = { sources: [main, ...stationList.filter((station) => station.parent_id === main.id)].map(source), tab: 0 };
    panel.tab = Math.max(0, panel.sources.findIndex((item) => item.id === id));
  } else {
    const blank = newSource();
    try { blank.timezone = Intl.DateTimeFormat().resolvedOptions().timeZone || ""; } catch { /* UTC */ }
    panel = { sources: [{ id: null, saved: null, draft: { ...blank, ...values }, blank: JSON.stringify(blank) }], tab: 0 };
  }
  panel.created = !main;
  $("station-slug").dataset.typed = "";
  const form = $("station-form");
  if (main) form.dataset.edit = String(main.id); else delete form.dataset.edit;
  finderHint = null;
  $("finder-input").value = "";
  $("finder-results").replaceChildren();
  $("finder-details").open = !main && !(values && values.stream_url);
  $("titles-group").open = false;
  $("connection-group").open = false;
  $("station-message").textContent = "";
  fillTimeZones();
  showSource();
  $("station-dialog").showModal();
  $("station-dialog").scrollTop = 0;
  (main ? $("source-tabs").children[panel.tab] : $("station-name")).focus();
}

// useStreamAddress takes an address of the stream finder into the open form.
function useStreamAddress(url, name) {
  $("station-url").value = url;
  const title = $("station-name");
  if (name && !title.value && !$("name-group").hidden) {
    title.value = name;
    title.dispatchEvent(new Event("input", { bubbles: true }));
  }
  $("station-url").dispatchEvent(new Event("input", { bubbles: true }));
  notice(t("Stream address filled in; save the station."));
  $("station-url").focus();
}

// extraSourcesPossible: an extra stream needs a main stream.
function extraSourcesPossible() {
  return Boolean(panel && $("station-dialog").open && (panel.sources[0].id || panel.sources[0].draft.stream_url));
}

function fillTimeZones() {
  const list = $("timezone-list");
  if (list.childElementCount) return;
  for (const zone of OasaTime.zones()) {
    const option = document.createElement("option");
    option.value = zone;
    list.appendChild(option);
  }
}

// closeStationPanel closes the panel; it asks first when input would be lost.
function closeStationPanel() {
  keepDraft();
  if (panelChanged() && !confirm(t("Close without saving the changes?"))) return;
  $("station-dialog").close();
}

class FieldError extends Error {
  constructor(message, field) { super(message); this.field = field; }
}

// checkSource throws a FieldError for input that the server would refuse.
function checkSource(v, isNewExtra) {
  const refuse = (message, field) => { throw new FieldError(message, field); };
  if (isNewExtra && !v.label.trim()) refuse(t("Enter a label for this source."), "source-label");
  if (!isNewExtra && !v.name.trim()) refuse(t("Enter a name."), "station-name");
  if (!isNewExtra && !/^[A-Za-z0-9][A-Za-z0-9_-]{0,100}$/.test(v.slug)) refuse(t("Invalid station identifier: use letters, digits, hyphens and underscores"), "station-slug");
  if (!/^https?:\/\/[^\s/]/i.test(v.stream_url.trim())) refuse(t("Enter an http:// or https:// stream address."), "station-url");
  if (ratedFormats.includes(v.format) && !goodRate(v)) refuse(estimateText(v), "station-bitrate");
  if (!/^\d+$/.test(v.segment_minutes) || Number(v.segment_minutes) < 1 || Number(v.segment_minutes) > 60) refuse(t("Invalid segment length: 1 to 60 minutes"), "segment-minutes");
  if (!/^\d+$/.test(v.retention_days) || Number(v.retention_days) < 1 || Number(v.retention_days) > 3650) refuse(t("Invalid retention period: 1 to 3650 days"), "retention-days");
  if (!validUserAgent(v.user_agent.trim())) refuse(t("The User-Agent may contain only printable ASCII characters, at most 256."), "station-user-agent");
  if (ignoreLines(v).length > 20) refuse(t("At most 20 ignore patterns."), "station-title-ignore");
  if ((v.latitude.trim() === "") !== (v.longitude.trim() === "")) refuse(t("Enter both coordinates or neither."), "station-latitude");
  if (v.country.trim() && !/^[A-Za-z]{2}$/.test(v.country.trim())) refuse(t("The country must be a two-letter ISO code, such as HU."), "station-country");
}

function ignoreLines(v) { return v.title_ignore.split(/\r?\n/).map((line) => line.trim()).filter(Boolean); }

// soundBody is the part of a request that says how the sound is saved. station
// is the source as it is now: what the chosen format does not use is kept.
function soundBody(v, station) {
  const kept = station ? { mode: station.mode, transcode_codec: station.transcode_codec, bitrate: station.bitrate } : { mode: "bypass", transcode_codec: "opus", bitrate: "96k" };
  if (v.format === "titles") return { ...kept, capture: "metadata" };
  if (v.format === "original") return { ...kept, mode: "bypass", profile: "legacy", capture: "audio" };
  if (v.format === "automatic") return { ...kept, profile: v.profile, capture: "audio" };
  const sound = { rate_mode: (v.format === "opus" || v.format === "mp3") && rateMode(v) !== ownRateMode(v.format) ? rateMode(v) : "", channels: v.channels,
    sample_rate: v.format === "opus" ? 0 : Number(v.sample_rate), effort: v.format === "aac" ? "" : v.effort };
  return { mode: "transcode", transcode_codec: v.format, bitrate: v.format === "flac" ? kept.bitrate : `${Number(v.bitrate)}k`, profile: "legacy", sound, capture: "audio" };
}

function sourceBody(v, station, isMain, password) {
  const body = { name: v.name.trim(), slug: v.slug, stream_url: v.stream_url.trim(), description: v.description, ...soundBody(v, station),
    segment_minutes: Number(v.segment_minutes), retention_days: Number(v.retention_days), retention_enabled: v.retention_enabled, password,
    auto_start: v.auto_start, user_agent: v.user_agent.trim(), metadata_log: v.metadata_log, title_order: v.title_order, title_ignore: ignoreLines(v) };
  if (isMain) {
    // The extra streams follow the station's time zone.
    body.timezone = canonicalZone(v.timezone);
    body.location = { name: v.location.trim(), country: v.country.trim().toUpperCase(), lat: v.latitude.trim() === "" ? null : Number(v.latitude),
      lon: v.longitude.trim() === "" ? null : Number(v.longitude) };
  }
  return body;
}

// saveSource saves one source and returns its ID.
async function saveSource(source, index, password) {
  const v = source.draft;
  const station = source.id && stationList.find((other) => other.id === source.id);
  if (index > 0 && !source.id) {
    const sound = soundBody(v, null);
    const body = { label: v.label.trim(), stream_url: v.stream_url.trim(), user_agent: v.user_agent.trim(), mode: sound.mode, transcode_codec: sound.transcode_codec,
      bitrate: sound.bitrate, sound: sound.sound || {}, segment_minutes: Number(v.segment_minutes), profile: sound.profile || "legacy" };
    if (v.source_slug.trim()) body.slug = v.source_slug.trim();
    const added = await request(`/api/stations/${panel.sources[0].id}/streams`, "POST", body);
    source.id = added.id;
    await loadStations();
    const child = stationList.find((other) => other.id === added.id);
    // The rest of the settings is saved like any other change.
    if (child && (v.format === "titles" || v.retention_enabled || Number(v.retention_days) !== child.retention_days)) {
      const values = { ...sourceValues(child), format: v.format, retention_enabled: v.retention_enabled, retention_days: v.retention_days };
      await request(`/api/stations/${child.id}/settings`, "POST", sourceBody(values, child, false, password));
    }
    return added.id;
  }
  const body = sourceBody(v, station, index === 0, password);
  if (source.id) {
    await request(`/api/stations/${source.id}/settings`, "POST", body);
    return source.id;
  }
  return (await request("/api/stations", "POST", body)).id;
}

let panelSaving = false;

// saveStationPanel saves every changed source, the main stream first. A refused
// source stays open with its input and the reason. useNow starts running
// sources again with the new settings and a new station for the first time.
async function saveStationPanel(useNow) {
  if (panelSaving) return;
  keepDraft();
  const created = panel.created;
  const password = $("station-password-field").hidden ? "" : $("station-password").value;
  const open = panel.tab;
  const changed = panel.sources.filter(sourceChanged);
  panelSaving = true;
  for (const id of ["station-save", "station-save-use"]) $(id).disabled = true;
  let current = open;
  try {
    for (const source of changed) {
      current = panel.sources.indexOf(source);
      checkSource(source.draft, current > 0 && !source.id);
    }
    for (const source of changed) {
      current = panel.sources.indexOf(source);
      if (source.draft.retention_enabled && !(source.saved && source.saved.retention_enabled) &&
          !confirm(t("Local segments older than {days} days can be removed after offload verification if the operator has enabled deletion. The remote copy and index remain. Continue?", { days: source.draft.retention_days }))) return;
      source.id = await saveSource(source, current, current === (open === "details" ? 0 : open) ? password : "");
      source.saved = { ...source.draft };
      if (current === 0) {
        $("station-form").dataset.edit = String(source.id);
        document.dispatchEvent(new CustomEvent("oasa:station-saved", { detail: { id: source.id, created, url: source.draft.stream_url } }));
      }
    }
    if (useNow && created) await request(`/api/stations/${panel.sources[0].id}/start`, "POST", {});
    let running = false;
    for (const source of created ? [] : changed) {
      const station = stationList.find((other) => other.id === source.id);
      if (!station || !station.is_running) continue;
      running = true;
      if (useNow) await request(`/api/stations/${source.id}/restart`, "POST", {});
    }
    $("station-dialog").close();
    notice(useNow ? t(created ? "Station saved; the recording is starting." : "Saved. The recording starts again with the new settings.")
      : created ? t("Station saved; recording can be started separately.") : running ? t("Station saved; the change takes effect at the next start.") : t("Station saved."));
  } catch (err) {
    panel.tab = open === "details" && current === 0 && !(err instanceof FieldError) ? "details" : current;
    if (err.field && $("station-details").contains($(err.field))) panel.tab = "details";
    if (err.field === "station-name" || err.field === "station-slug") panel.tab = panel.sources[0].id && current === 0 ? "details" : current;
    showSource();
    $("station-message").textContent = err.message;
    const field = err.field && $(err.field);
    if (field) {
      const box = field.closest("details");
      if (box) box.open = true;
      field.focus();
    } else $("station-dialog").scrollTop = 0;
  } finally {
    panelSaving = false;
    for (const id of ["station-save", "station-save-use"]) $(id).disabled = false;
    if (authenticated) loadStations().then(() => loadCoverage(true)).catch((err) => notice(err.message));
  }
}

$("station-form").noValidate = true;
$("station-form").addEventListener("submit", (event) => { event.preventDefault(); saveStationPanel(false); });
$("station-save-use").addEventListener("click", () => saveStationPanel(true));
$("station-add").addEventListener("click", () => openStationPanel(null));
$("station-cancel").addEventListener("click", closeStationPanel);
$("station-close").addEventListener("click", closeStationPanel);
$("station-dialog").addEventListener("cancel", (event) => { event.preventDefault(); closeStationPanel(); });
$("station-form").addEventListener("input", (event) => {
  if (event.target.closest(".finder")) return;
  // A type that was not chosen follows the format.
  const source = panel.sources[panel.tab === "details" ? 0 : panel.tab];
  if (event.target.name === "format" && !source.draft.rate_mode) $("station-rate-mode").value = ownRateMode(event.target.value);
  // The identifier follows the name of a new station until it is typed.
  const slug = $("station-slug");
  if (event.target === $("station-name") && !slug.readOnly && slug.dataset.typed !== "1") slug.value = $("station-name").value.trim() ? slugFrom($("station-name").value) : "";
  if (event.target === slug) slug.dataset.typed = slug.value ? "1" : "";
  drawSoundFields();
  keepDraft();
  drawSourceTabs();
});
$("station-timezone-browser").addEventListener("click", () => {
  try { $("station-timezone").value = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC"; } catch { $("station-timezone").value = "UTC"; }
});
