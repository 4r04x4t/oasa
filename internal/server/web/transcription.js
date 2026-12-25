"use strict";
// Transcription-plus: the day's transcript pane synced to playback, the
// engine status panel, per-station automatic transcription and search. It
// uses the helpers of app.js ($, t, request, notice, button, cell, ...),
// which is loaded first.

// original is the transcript itself; lines are shown, possibly translated.
let transcriptPane = { station: "", day: "", lines: [], original: [], current: -1 };
let autoRuleStation = "";

// engineLabel names a transcription engine in the interface.
function engineLabel(name) {
  if (name === "local") return t("Local");
  if (name === "workers-ai") return t("Cloudflare Workers AI (free tier)");
  if (name === "cloud") return t("External provider (paid)");
  if (name === "auto") return t("Automatic (engine order)");
  return name;
}

// transcriptLanguages are the codes the transcript forms offer.
let transcriptLanguages = [];

// offerLanguages lists them in a form, with value, or the code chosen now,
// even when it is not offered any more.
function offerLanguages(select, value = select.value) {
  const codes = ["auto", ...transcriptLanguages];
  if (!codes.includes(value)) codes.push(value);
  updateOptions(select, codes.map((code) => [code, code === "auto" ? t("Automatic") : languageName(code) || code]));
  select.value = value;
}

function utcDay(ms) {
  return new Date(ms).toISOString().slice(0, 10);
}

// transcriptPaneLoad shows the transcript of a station's UTC day.
async function transcriptPaneLoad(station, day) {
  if (!station) return;
  if (!day) day = utcDay(Date.now());
  const params = new URLSearchParams({ station_id: station, date: day });
  const data = await request(`/api/transcription/day?${params}`);
  if ($("station-select").value !== station) return;
  const lines = data.segments || [];
  transcriptPane = { station, day, lines, original: lines, current: -1 };
  renderTranscriptPane();
}

function renderTranscriptPane() {
  const list = $("transcript-pane-lines");
  list.replaceChildren();
  transcriptPane.current = -1;
  const zone = displayZone(zoneOf(transcriptPane.station));
  const count = transcriptPane.lines.length;
  $("transcript-pane-status").textContent = count === 0 ? t("No transcript for this day.")
    : t("{count} transcript lines. Times are archive times; the current line is highlighted during playback.", { count });
  $("transcript-pane-downloads").hidden = count === 0;
  for (const format of ["txt", "text", "srt", "vtt", "json"]) {
    const params = new URLSearchParams({ station_id: transcriptPane.station, date: transcriptPane.day, format, download: "1" });
    $(`transcript-day-${format}`).href = `/api/transcription/day?${params}`;
  }
  transcriptPane.lines.forEach((line, index) => {
    const item = document.createElement("li");
    const start = OasaTime.firstMs(line.start);
    const seek = button(OasaTime.wall(start, zone).slice(11, 19), () => {
      playAt(new Date(start).toISOString()).catch((err) => notice(err.message));
    });
    seek.className = "transcript-time";
    seek.setAttribute("aria-label", t("Play from {time}", { time: OasaTime.stamp(start, zone) }));
    const text = document.createElement("span");
    text.textContent = line.text;
    if (line.confidence !== null && line.confidence < 0.5) {
      text.className = "low-confidence";
      text.title = t("Low recognition confidence");
    }
    item.append(seek, " ", text);
    item.dataset.index = String(index);
    list.appendChild(item);
  });
}

// highlightTranscript marks the line being played and keeps it in view.
function highlightTranscript() {
  if (!playback || playback.station !== transcriptPane.station || transcriptPane.lines.length === 0) return;
  const now = playback.start + $("audio").currentTime * 1000;
  let index = -1;
  for (let i = 0; i < transcriptPane.lines.length; i++) {
    if (Date.parse(transcriptPane.lines[i].start) <= now) index = i;
    else break;
  }
  if (index >= 0 && now > Date.parse(transcriptPane.lines[index].end) + 5000) index = -1;
  if (index === transcriptPane.current) return;
  const list = $("transcript-pane-lines");
  const previous = list.querySelector("li.current");
  if (previous) { previous.classList.remove("current"); previous.removeAttribute("aria-current"); }
  transcriptPane.current = index;
  if (index < 0) return;
  const item = list.children[index];
  if (!item) return;
  item.classList.add("current");
  item.setAttribute("aria-current", "true");
  if ($("transcript-pane").open && !list.contains(document.activeElement)) item.scrollIntoView({ block: "nearest" });
}

$("audio").addEventListener("timeupdate", highlightTranscript);

// The engine status panel.
async function loadTranscriptionStatus() {
  const data = await request("/api/transcription/status");
  transcriptLanguages = data.languages;
  for (const id of ["auto-language", "transcript-language"]) offerLanguages($(id));
  const items = [];
  const configured = data.engines.filter((engine) => engine.configured);
  items.push(t("Automatic engine order: {order}.", { order: data.order.join(", ") }));
  const local = data.engines.find((engine) => engine.name === "local");
  items.push(local && local.configured ? (data.local_model_present ? t("Local whisper.cpp model: present.") : t("Local whisper.cpp model: missing."))
    : t("Local whisper.cpp: not configured."));
  if (data.workers_ai) {
    const budget = data.workers_ai.budget;
    items.push(t("Workers AI today: {used} of {limit} Neurons used, {left} left (about {minutes} audio minutes); resets at 00:00 UTC.",
      { used: Math.round(budget.used), limit: Math.round(budget.limit), left: Math.round(budget.left), minutes: data.workers_ai.minutes_left }));
  } else {
    items.push(t("Workers AI: not configured."));
  }
  const paid = data.engines.find((engine) => engine.name === "cloud");
  if (paid && paid.configured) {
    items.push(paid.automatic ? t("The paid external API may be chosen automatically.") : t("The paid external API is used only when chosen for a request."));
  }
  const queue = data.queue || {};
  items.push(t("Queue: {pending} waiting, {running} running, {budget} waiting for the daily budget, {busy} waiting for a busy provider.",
    { pending: (queue.pending || 0) + (queue.held_unavailable || 0), running: queue.running || 0, budget: queue.held_daily_budget || 0,
      busy: queue.held_rate_limited || 0 }));
  if (configured.length === 0) items.push(t("Transcription is not configured."));
  const list = $("transcription-status");
  list.replaceChildren(...items.map((text) => { const li = document.createElement("li"); li.textContent = text; return li; }));
  $("workers-ai-privacy").hidden = !data.engines.some((engine) => engine.name === "workers-ai" && engine.configured);
}

// Automatic transcription settings of the selected station.
async function loadAutoRule() {
  const station = $("station-select").value;
  if (!station) { $("auto-transcription").hidden = true; return; }
  $("auto-transcription").hidden = false;
  const form = $("auto-form");
  const data = await request(`/api/transcription/auto?station_id=${encodeURIComponent(station)}`);
  if ($("station-select").value !== station || (autoRuleStation === station && formInUse(form))) return;
  autoRuleStation = station;
  delete form.dataset.unsaved;
  $("auto-enabled").checked = data.enabled;
  $("auto-mode").value = data.mode;
  offerLanguages($("auto-language"), data.language);
  $("auto-window-start").value = data.window_start_local;
  $("auto-window-end").value = data.window_end_local;
  $("auto-titles").value = (data.titles || []).join(", ");
  $("auto-categories").value = (data.categories || []).join(", ");
  const parts = [t("Station time zone: {zone}; stored in UTC as {start}–{end}.", { zone: data.timezone, start: data.window_start, end: data.window_end })];
  if (data.enabled && data.planned_until) parts.push(t("Planned until {time}.", { time: OasaTime.stamp(Date.parse(data.planned_until), displayZone(data.timezone)) }));
  if (data.last_error) parts.push(t("Last problem: {error}", { error: t(data.last_error) }));
  $("auto-status").textContent = parts.join(" ");
  const admin = currentUser && currentUser.role === "admin";
  for (const element of form.elements) element.disabled = !admin;
}

function splitList(text) {
  return text.split(",").map((item) => item.trim()).filter(Boolean);
}

$("auto-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const station = Number($("station-select").value);
    const enabling = $("auto-enabled").checked;
    if (enabling && !$("workers-ai-privacy").hidden &&
        !confirm(t("Automatic transcripts may use Workers AI, which sends the audio to Cloudflare. Continue?"))) return;
    await request("/api/transcription/auto", "POST", {
      station_id: station, enabled: enabling, mode: $("auto-mode").value, language: $("auto-language").value,
      window_start: $("auto-window-start").value, window_end: $("auto-window-end").value, window_zone: "station",
      titles: splitList($("auto-titles").value), categories: splitList($("auto-categories").value),
    });
    autoRuleStation = "";
    notice(t("Automatic transcription settings saved."));
    await loadAutoRule();
  } catch (err) { notice(err.message); }
});

$("station-select").addEventListener("change", () => {
  transcriptPane = { station: "", day: "", lines: [], original: [], current: -1 };
  renderTranscriptPane();
  autoRuleStation = "";
  loadAutoRule().catch((err) => notice(err.message));
});

// Search.
function fillSearchStations() {
  const select = $("search-station");
  const items = [["", t("All stations")]].concat(stationList.map((station) => [String(station.id), station.name]));
  updateOptions(select, items);
}

async function runSearch() {
  const params = new URLSearchParams({ q: $("search-text").value.trim() });
  if ($("search-station").value) params.set("station", $("search-station").value);
  if ($("search-from").value) params.set("from", $("search-from").value);
  if ($("search-to").value) params.set("to", $("search-to").value);
  params.set("limit", "50");
  const data = await request(`/api/search?${params}`);
  const rows = $("search-rows");
  rows.replaceChildren();
  $("search-summary").textContent = data.hits.length === 0 ? t("No results.") : t("{count} results, best matches first.", { count: data.hits.length });
  const kinds = { transcript: t("speech"), track: t("track"), programme: t("programme"), llm: t("AI summary or translation") };
  const admin = currentUser && currentUser.role === "admin";
  for (const hit of data.hits) {
    const row = document.createElement("tr");
    const start = Date.parse(hit.start_time);
    cell(row, OasaTime.stamp(start, displayZone(zoneOf(hit.station_id))));
    cell(row, hit.station_name);
    cell(row, kinds[hit.kind] || hit.kind);
    const text = cell(row, "");
    for (const part of hit.parts) {
      if (part.match) {
        const mark = document.createElement("mark");
        mark.textContent = part.text;
        text.appendChild(mark);
      } else {
        text.appendChild(document.createTextNode(part.text));
      }
    }
    const actions = cell(row, "");
    actions.append(button(t("Open in the timeline"), () => openSearchHit(hit, false).catch((err) => notice(err.message))),
      button(t("Play"), () => openSearchHit(hit, true).catch((err) => notice(err.message))));
    if (admin && hit.clip.start_time) {
      actions.append(button(t("Clip with padding"), async () => {
        try {
          await request("/api/exports/slice", "POST", { station_id: hit.clip.station_id, start_time: hit.clip.start_time,
            end_time: hit.clip.end_time, title: t("Search: {text}", { text: hit.snippet }).slice(0, 200) });
          notice(t("The clip has been queued for processing."));
          await loadClips(1);
        } catch (err) { notice(err.message); }
      }));
    }
    rows.appendChild(row);
  }
}

// openSearchHit loads the hit's station and day in the Archive section and
// points the timeline at it, optionally playing from there.
async function openSearchHit(hit, play) {
  const station = String(hit.station_id);
  if ($("station-select").value !== station) {
    $("station-select").value = station;
    $("station-select").dispatchEvent(new Event("change"));
  }
  $("day").value = utcDay(Date.parse(hit.start_time));
  await loadTimeline();
  const ms = OasaTime.firstMs(hit.start_time);
  setInstantInput($("play-time"), ms);
  if (timeline) timeline.setCursor(ms);
  showPage("listen");
  if (play) await playAt(new Date(ms).toISOString());
}

$("search-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try { await runSearch(); } catch (err) { notice(err.message); }
});

// loadTranscriptionPlus refreshes the parts of this file on each poll.
// loadStations() refills the search stations as soon as they arrive; this
// call covers a poll in which the station list did not change.
async function loadTranscriptionPlus() {
  fillSearchStations();
  await Promise.all([loadTranscriptionStatus(), loadAutoRule()]);
}
