"use strict";
// Language model summaries and translations: the summary card and the
// translated-transcript toggle beside the day's transcript, the provider
// panel, and per-station automatic summaries and translations. It uses the
// helpers of app.js and transcription.js, which are loaded first.

let llmStatus = null;
let llmPane = { station: "", day: "", summaryID: 0 };
let llmAutoStation = "";
// The station the summary card is set to and the language of its automatic
// summaries.
let llmSummary = { station: "", language: "" };

// languageName is "" for a code that the browser does not know.
function languageName(code) {
  const names = { en: t("English"), hu: t("Hungarian"), de: t("German") };
  if (names[code]) return names[code];
  try { return new Intl.DisplayNames([locale], { type: "language", fallback: "none" }).of(code) || ""; } catch { return ""; }
}

function languageLabel(code) {
  const name = languageName(code);
  return name ? `${name} (${code})` : code;
}

// providerLabel names a language model provider and says where text goes.
function providerLabel(name) {
  if (name === "workers-ai") return t("Cloudflare Workers AI (free tier; text is sent to Cloudflare)");
  if (name === "local") return t("local server (text stays on your network)");
  if (name === "anthropic") return t("Claude API (paid; text is sent to Anthropic)");
  return name;
}

// llmAllowed reports whether the user may use the language model endpoints:
// administrators, or everybody with OASA_LLM_USERS. The parts of this file
// stay hidden for others, so the page never sends requests that are refused.
function llmAllowed() {
  return llmStatus.users || (currentUser && currentUser.role === "admin");
}

async function loadLLMStatus() {
  llmStatus = await request("/api/llm/status");
  const items = [];
  const usable = llmStatus.providers.filter((p) => p.configured && p.listed);
  if (usable.length === 0) items.push(t("No language model is configured."));
  else items.push(t("Language models in order: {list}.", { list: usable.map((p) => `${providerLabel(p.name)} – ${p.model}`).join("; ") }));
  if (usable.some((p) => p.paid)) items.push(t("The paid Claude API is used only for requests made by a person, never automatically. It costs money."));
  if (llmStatus.workers_ai_budget) {
    const b = llmStatus.workers_ai_budget;
    items.push(t("Workers AI budget today (shared with transcription): {used} of {limit} Neurons used.", { used: Math.round(b.used), limit: Math.round(b.limit) }));
  }
  const queue = llmStatus.queue || {};
  items.push(t("Summary and translation queue: {pending} waiting, {running} running, {budget} waiting for the daily budget.",
    { pending: queue.pending || 0, running: queue.running || 0, budget: queue.held_daily_budget || 0 }));
  $("llm-status").replaceChildren(...items.map((text) => { const li = document.createElement("li"); li.textContent = text; return li; }));
  const first = usable[0];
  $("llm-pane").hidden = usable.length === 0 || !llmAllowed();
  $("llm-providers-note").textContent = first ? t("Summaries and translations use: {provider}. They are machine-generated and may contain errors.", { provider: providerLabel(first.name) }) : "";
  const targets = llmStatus.targets || [];
  updateSummaryLanguages();
  updateOptions($("llm-transcript-lang"), [["", t("the original language")]].concat(targets.map((code) => [code, languageLabel(code)])));
  updateOptions($("llm-auto-language"), [["", t("Interface default")]].concat(targets.map((code) => [code, languageLabel(code)])));
}

// updateSummaryLanguages lists the languages of the summary card: the
// translation targets and the language of the automatic summaries.
function updateSummaryLanguages() {
  const codes = new Set([...(llmStatus.targets || []), llmStatus.default_language, llmSummary.language].filter(Boolean));
  updateOptions($("llm-summary-lang"), Array.from(codes, (code) => [code, languageLabel(code)]));
}

// llmText changes a text only when it differs: the poll must not make screen
// readers say it again.
function llmText(id, text) {
  if ($(id).textContent !== text) $(id).textContent = text;
}

function llmDayParams(extra) {
  return new URLSearchParams(Object.assign({ station_id: llmPane.station, date: llmPane.day }, extra));
}

// llmPaneReset empties the card for a station's UTC day, or until a day is
// loaded when station is "".
function llmPaneReset(station, day) {
  llmPane = { station, day, summaryID: 0 };
  $("llm-summary-text").textContent = "";
  $("llm-summary-downloads").hidden = true;
  $("llm-summary-status").textContent = t("No summary for this day.");
  $("llm-transcript-lang").value = "";
  $("llm-translation-status").textContent = "";
  $("llm-translation-downloads").hidden = true;
  for (const id of ["llm-summarize", "llm-translate", "llm-transcript-lang"]) $(id).disabled = !station;
}

// llmPaneLoad shows the summary of a station's UTC day and resets the
// translation toggle.
async function llmPaneLoad(station, day) {
  if (!station || $("station-select").value !== station || !llmStatus || $("llm-pane").hidden) return;
  if (!day) day = utcDay(Date.now());
  if (llmPane.station !== station || llmPane.day !== day) llmPaneReset(station, day);
  const pane = llmPane;
  const lang = $("llm-summary-lang").value;
  const data = await request(`/api/llm/results?${llmDayParams({ kind: "summary", lang })}`);
  if (llmPane !== pane || $("llm-summary-lang").value !== lang) return;
  const result = data.results[0];
  const pending = data.jobs.find((job) => job.kind === "summary" && job.lang === lang && job.status !== "failed");
  const failed = data.jobs.find((job) => job.kind === "summary" && job.lang === lang && job.status === "failed");
  llmText("llm-summary-text", result ? result.text : "");
  $("llm-summary-downloads").hidden = !result;
  pane.summaryPending = Boolean(pending);
  llmPane.summaryID = result ? result.id : 0;
  if (result) {
    $("llm-summary-txt").href = `/api/llm/results/${result.id}/download?format=txt`;
    $("llm-summary-md").href = `/api/llm/results/${result.id}/download?format=md`;
    llmText("llm-summary-status", t("Machine-generated by {provider} ({model}).", { provider: providerLabel(result.provider), model: result.model }));
  } else if (pending) {
    llmText("llm-summary-status", pending.hold_reason === "daily_budget" ? t("Summary queued; waiting for the daily Workers AI budget.") : t("Summary queued."));
  } else if (failed) {
    llmText("llm-summary-status", t("The summary failed: {error}", { error: t(failed.error) }));
  } else {
    llmText("llm-summary-status", t("No summary for this day."));
  }
  if ($("llm-transcript-lang").value) await showTranslation();
}

$("llm-summarize").addEventListener("click", async () => {
  try {
    const data = await request("/api/llm/summarize", "POST", { station_id: Number(llmPane.station), date: llmPane.day,
      lang: $("llm-summary-lang").value, refresh: llmPane.summaryID !== 0 });
    notice(data.status === "completed" ? t("The summary is ready.") : t("Summary queued."));
    await llmPaneLoad(llmPane.station, llmPane.day);
  } catch (err) { notice(err.message); }
});

$("llm-summary-lang").addEventListener("change", () => { llmPaneLoad(llmPane.station, llmPane.day).catch((err) => notice(err.message)); });

// showTranslation swaps the transcript pane to a translation, or back.
async function showTranslation() {
  const lang = $("llm-transcript-lang").value;
  const pane = llmPane;
  if (!lang) {
    pane.translationPending = false;
    showTranscriptLines(transcriptPane.original);
    llmText("llm-translation-status", "");
    $("llm-translation-downloads").hidden = true;
    return;
  }
  const data = await request(`/api/llm/results?${llmDayParams({ kind: "translation", lang })}`);
  if (llmPane !== pane || $("llm-transcript-lang").value !== lang) return;
  const result = data.results[0];
  const pending = data.jobs.find((job) => job.kind === "translation" && job.lang === lang && job.status !== "failed");
  const failed = data.jobs.find((job) => job.kind === "translation" && job.lang === lang && job.status === "failed");
  pane.translationPending = Boolean(pending);
  // A result without an id is put together from the day's translated
  // transcripts; only a translation of the whole day has downloads.
  $("llm-translation-downloads").hidden = !result || !result.segments || !result.id;
  if (!result || !result.segments) {
    showTranscriptLines(transcriptPane.original);
    llmText("llm-translation-status", pending ? t("Translation queued.")
      : failed ? t("The translation failed: {error}", { error: t(failed.error) })
      : t("No translation yet; use the button to translate the day's transcript."));
    return;
  }
  showTranscriptLines(result.segments.map((s) => ({ start: s.start, end: s.end, text: s.text, confidence: null })));
  if (!result.id) {
    llmText("llm-translation-status", pending ? t("Translation queued.")
      : failed ? t("The translation failed: {error}", { error: t(failed.error) })
      : t("Machine translation of the transcripts translated so far; times are kept."));
    return;
  }
  llmText("llm-translation-status", t("Machine translation by {provider} ({model}); times are kept.", { provider: providerLabel(result.provider), model: result.model }));
  for (const format of ["srt", "vtt", "txt"]) $(`llm-translation-${format}`).href = `/api/llm/results/${result.id}/download?format=${format}`;
}

// showTranscriptLines draws the transcript pane again only for other lines,
// so that the poll does not take the focus from one of them.
function showTranscriptLines(lines) {
  const changed = JSON.stringify(lines) !== JSON.stringify(transcriptPane.lines);
  transcriptPane.lines = lines;
  if (changed) renderTranscriptPane();
}

$("llm-transcript-lang").addEventListener("change", () => {
  $("llm-translation-downloads").hidden = true;
  showTranslation().catch((err) => notice(err.message));
});

$("llm-translate").addEventListener("click", async () => {
  const lang = $("llm-transcript-lang").value;
  if (!lang) { notice(t("Choose a language to translate to.")); return; }
  try {
    const data = await request("/api/llm/translate", "POST", { station_id: Number(llmPane.station), date: llmPane.day, lang });
    notice(data.status === "completed" ? t("The translation is ready.") : t("Translation queued."));
    await showTranslation();
  } catch (err) { notice(err.message); }
});

// Automatic summaries and translations of the selected station.
async function loadLLMAutoRule() {
  const station = $("station-select").value;
  const usable = llmStatus && llmStatus.providers.some((p) => p.configured && p.listed);
  $("llm-auto").hidden = !station || !usable || !llmAllowed();
  if ($("llm-auto").hidden) return;
  const form = $("llm-auto-form");
  const data = await request(`/api/llm/auto?station_id=${encodeURIComponent(station)}`);
  if ($("station-select").value !== station) return;
  const language = data.summary_language || llmStatus.default_language || "";
  if (llmSummary.station !== station || llmSummary.language !== language) {
    llmSummary = { station, language };
    updateSummaryLanguages();
    if (language) $("llm-summary-lang").value = language;
    await llmPaneLoad(llmPane.station, llmPane.day);
    if ($("station-select").value !== station) return;
  }
  if (llmAutoStation === station && formInUse(form)) return;
  llmAutoStation = station;
  delete form.dataset.unsaved;
  $("llm-auto-summarize").checked = data.summarize_day;
  $("llm-auto-notes").checked = data.in_notes;
  $("llm-auto-language").value = data.summary_language || "";
  const box = $("llm-auto-targets");
  box.replaceChildren();
  for (const code of llmStatus.targets || []) {
    const input = document.createElement("input");
    input.type = "checkbox";
    input.id = `llm-auto-target-${code}`;
    input.value = code;
    input.checked = (data.translate_to || []).includes(code);
    const label = document.createElement("label");
    label.htmlFor = input.id;
    label.textContent = languageLabel(code);
    box.append(input, " ", label, " ");
  }
  $("llm-auto-status").textContent = t("Off by default. Automatic work never uses the paid Claude API and stays within the daily Workers AI budget.");
  const admin = currentUser && currentUser.role === "admin";
  for (const element of form.elements) element.disabled = !admin;
}

$("llm-auto-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const targets = [...$("llm-auto-targets").querySelectorAll("input:checked")].map((input) => input.value);
    await request("/api/llm/auto", "POST", { station_id: Number($("station-select").value), summarize_day: $("llm-auto-summarize").checked,
      translate_to: targets, summary_language: $("llm-auto-language").value, in_notes: $("llm-auto-notes").checked });
    llmAutoStation = "";
    notice(t("Automatic summary and translation settings saved."));
    await loadLLMAutoRule();
  } catch (err) { notice(err.message); }
});

$("station-select").addEventListener("change", () => {
  llmPaneReset("", "");
  llmAutoStation = "";
  loadLLMAutoRule().catch((err) => notice(err.message));
});

// loadLLM refreshes the parts of this file on each poll.
async function loadLLM() {
  await loadLLMStatus();
  await loadLLMAutoRule();
  // A day loaded before the status arrived is still to be shown, and a queued
  // summary or translation of the day shown appears once it is ready.
  if (!llmPane.station && transcriptPane.station) await llmPaneLoad(transcriptPane.station, transcriptPane.day);
  else if (llmPane.summaryPending || llmPane.translationPending) await llmPaneLoad(llmPane.station, llmPane.day);
}
