"use strict";
// Uploads to Archive.org: the status that is always in view, the stations that
// upload every finished day, and the dialog that uploads a chosen part, a
// recorded file or a clip. Runs after app.js, pages.js and stations.js.

let uploadsData = null;
let uploadTimer = 0;

function stationName(id) {
  const station = stationList.find((other) => other.id === id);
  return station ? station.name : "";
}

function nextUpload(data) {
  return (data.stations || []).filter((u) => u.enabled && u.next_upload).sort((a, b) => Date.parse(a.next_upload) - Date.parse(b.next_upload))[0];
}

function uploadTimeText(iso) {
  return new Date(iso).toLocaleString(language === "hu" ? "hu-HU" : "en-GB", { day: "numeric", month: "long", hour: "2-digit", minute: "2-digit" });
}

// uploadState sums the overview up: {kind: "busy", "waiting", "problem" or
// "idle", title, detail, percent}.
function uploadState(data) {
  const queue = data.queue || {};
  const next = nextUpload(data);
  const nextText = next ? t("Next: {name}, {time}", { name: next.name, time: uploadTimeText(next.next_upload) }) : t("No automatic upload is switched on.");
  if (!data.archive_configured) return { kind: "idle", title: t("Nothing is uploading"), detail: t("Archive.org is not configured on the server.") };
  if (data.paused) return { kind: "problem", title: t("Uploads are paused"), detail: t(queue.reason === "paused_manual" ? "Archive.org uploads are paused by an administrator." : "The Archive.org queue is paused because the keys were rejected.") };
  const waiting = queue.pending || 0;
  const more = waiting > 0 ? t("{n} more waiting", { n: waiting }) : "";
  if (queue.current) {
    const percent = queue.current.size_bytes > 0 ? Math.floor(queue.current.sent_bytes / queue.current.size_bytes * 100) : 0;
    const what = [stationName(queue.current.station_id), queue.current.item_id].filter(Boolean).join(", ");
    // Everything is sent; Archive.org answers after it has stored the file.
    return { kind: "busy", title: percent >= 100 ? t("Finishing the upload") : t("Uploading now: {n}%", { n: percent }), detail: [what, more].filter(Boolean).join(" · "), percent };
  }
  const preparing = (data.requested || []).filter((item) => item.status === "pending" || item.status === "running");
  if (preparing.length) return { kind: "waiting", title: t("Preparing an upload"), detail: preparing[0].title };
  if (waiting > 0) return { kind: "waiting", title: t(waiting === 1 ? "1 file waits for its upload" : "{n} files wait for their upload", { n: waiting }), detail: queue.next_allowed_at ? t("Continues at {time}", { time: uploadTimeText(queue.next_allowed_at) }) : "" };
  const failed = (queue.failed || 0) + (queue.conflict || 0) + (data.requested || []).filter((item) => item.status === "failed").length;
  if (failed > 0) return { kind: "problem", title: t(failed === 1 ? "1 upload failed" : "{n} uploads failed", { n: failed }), detail: t("Open Uploads to see why.") };
  if (queue.verifying > 0) return { kind: "waiting", title: t("Sent; Archive.org is checking it"), detail: nextText };
  return { kind: "idle", title: t("Nothing is uploading"), detail: nextText };
}

function progressBar(percent) {
  const bar = element("span", "progress");
  bar.setAttribute("role", "progressbar");
  bar.setAttribute("aria-valuemin", "0");
  bar.setAttribute("aria-valuemax", "100");
  bar.setAttribute("aria-valuenow", String(percent));
  bar.setAttribute("aria-label", t("Upload progress"));
  bar.appendChild(element("i")).style.width = `${percent}%`;
  return bar;
}

function drawUploadStatus() {
  const state = uploadState(uploadsData);
  const side = $("upload-status");
  side.hidden = !authenticated;
  side.className = `upload-status ${state.kind}`;
  side.replaceChildren(element("strong", "", state.title));
  if (state.percent !== undefined) side.appendChild(progressBar(state.percent));
  if (state.detail) side.appendChild(element("span", "", state.detail));
  const box = $("upload-now");
  box.className = `upload-now ${state.kind}`;
  const text = element("div");
  text.appendChild(element("strong", "", state.title));
  if (state.detail) text.appendChild(element("p", "", state.detail));
  box.replaceChildren(text);
  if (state.percent !== undefined) text.after(progressBar(state.percent));
}

// ruleBody is the request that saves a station's daily rule as it is.
function ruleBody(rule) {
  const { station_id, enabled, upload, item_prefix, format, first_day, delete_after_verify, delete_recordings, destinations, period, update_metadata,
    late_transcripts, late_audio, skip_partial, upload_indexes, upload_clips } = rule;
  return { station_id, enabled, upload, item_prefix, format, first_day, delete_after_verify, delete_recordings, destinations, period, update_metadata,
    late_transcripts, late_audio, skip_partial, upload_indexes, upload_clips, rights_confirmed: Boolean(rule.rights_confirmed_at) };
}

async function switchRule(rule, on) {
  await request("/api/daily-archive/rules", "POST", { ...ruleBody(rule), enabled: on });
  notice(on ? t("{name}: every finished day is uploaded from now on.", { name: rule.station }) : t("{name}: the automatic upload is off.", { name: rule.station }));
  await loadDaily();
  await loadUploads();
}

// drawAutoUploads lists the stations with an automatic upload, and those that
// record and could have one.
function drawAutoUploads() {
  const list = $("auto-uploads");
  if (list.contains(document.activeElement) && list.matches(":active")) return;
  const focused = list.contains(document.activeElement) ? document.activeElement.dataset.station : "";
  list.replaceChildren();
  for (const u of uploadsData.stations || []) {
    const station = stationList.find((other) => other.id === u.station_id);
    if (!station || (!u.has_rule && !savesAudio(station))) continue;
    const rule = dailyRules.find((other) => other.station_id === u.station_id);
    const uploads = Boolean(rule && (rule.upload || (rule.destinations || []).length));
    const on = u.enabled && uploads;
    const item = document.createElement("li");
    const text = element("div");
    text.appendChild(element("strong", "", u.name));
    text.appendChild(element("small", "", on ? [t("Next upload: {time}", { time: u.next_upload ? uploadTimeText(u.next_upload) : "–" }), u.last_upload ? t("last: {time}", { time: uploadTimeText(u.last_upload) }) : ""].filter(Boolean).join(" · ")
      : uploads ? t("The settings are saved, but nothing is sent until you switch it on.") : u.enabled ? t("Days are joined on this server only.") : t("Not set up.")));
    if (u.failures > 0) text.appendChild(element("span", "bad", t(u.failures === 1 ? "1 upload failed" : "{n} uploads failed", { n: u.failures })));
    const acts = element("div", "acts");
    acts.appendChild(element("span", `badge ${on ? "on" : uploads ? "waiting" : ""}`, on ? t("On") : t("Off")));
    if (isAdmin()) {
      if (uploads) {
        const toggle = button(on ? t("Switch off") : t("Switch on"), () => switchRule(rule, !on));
        toggle.classList.toggle("main", !on);
        toggle.dataset.station = String(u.station_id);
        toggle.setAttribute("aria-label", on ? t("Switch off the automatic upload of {name}", { name: u.name }) : t("Switch on the automatic upload of {name}", { name: u.name }));
        acts.appendChild(toggle);
      }
      acts.appendChild(button(uploads || u.enabled ? t("Settings") : t("Set up"), () => openDailyRule(u.station_id)));
    }
    item.append(text, acts);
    list.appendChild(item);
    if (focused && focused === String(u.station_id)) { const again = acts.querySelector("[data-station]"); if (again) again.focus(); }
  }
  if (!list.children.length) list.appendChild(element("li", "", t("No station records audio yet.")));
}

// renderUploads is called with every new overview.
function renderUploads(data) {
  uploadsData = data;
  drawUploadStatus();
  drawAutoUploads();
  // While something is being sent or prepared the status moves every 3 s.
  clearTimeout(uploadTimer);
  if (["busy", "waiting"].includes(uploadState(data).kind) && ((data.queue || {}).current || (data.requested || []).length)) {
    uploadTimer = setTimeout(async () => {
      if (!authenticated || document.visibilityState !== "visible") return;
      try { renderUploads(await request("/api/uploads/overview")); } catch { /* the next poll tries again */ }
    }, 3000);
  }
}

$("upload-status").addEventListener("click", () => showPage("uploads"));

// ---- Upload dialog ----

// uploadWhat is what the dialog uploads: {station, start, end} in milliseconds
// and, when it is a finished file, its segment or clip ID.
let uploadWhat = null;

function itemName(station, start) {
  const stamp = new Date(start).toISOString();
  const slug = slugFrom(station ? station.slug : "radio").slice(0, 80);
  return `${slug}-${stamp.slice(0, 10).replace(/-/g, "")}-${stamp.slice(11, 16).replace(":", "")}`;
}

function openUploadDialog(what) {
  const station = stationList.find((other) => other.id === what.station);
  uploadWhat = what;
  $("upload-form").reset();
  $("upload-message").textContent = "";
  const zone = displayZone(station && station.timezone);
  const range = OasaTime.range(what.start, what.end, zone);
  $("upload-what").textContent = [station ? station.name : "", what.title, range, formatLength((what.end - what.start) / 1000)].filter(Boolean).join(" · ");
  $("upload-title").value = what.title || [station ? station.name : "", range].filter(Boolean).join(", ");
  $("upload-item").value = itemName(station, what.start);
  $("upload-format-field").hidden = Boolean(what.clip);
  drawUploadFormat();
  $("upload-dialog").showModal();
}

function chosenUploadFormat() { return $("upload-form").elements.format.value; }

function drawUploadFormat() {
  const format = chosenUploadFormat();
  const info = clipOptions && clipOptions[format];
  const rates = info && info.bitrates || [];
  $("upload-bitrate-field").hidden = rates.length === 0;
  updateOptions($("upload-bitrate"), rates.map((rate) => [rate, rate.replace("k", " kbit/s")]));
  if (info && info.default_bitrate) $("upload-bitrate").value = info.default_bitrate;
}

$("upload-form").addEventListener("change", (event) => { if (event.target.name === "format") drawUploadFormat(); });
$("upload-cancel").addEventListener("click", () => $("upload-dialog").close());
$("upload-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const what = uploadWhat;
  const format = chosenUploadFormat();
  const publish = { item_id: $("upload-item").value, title: $("upload-title").value, description: $("upload-description").value, rights_confirmed: $("upload-rights").checked };
  $("upload-send").disabled = true;
  try {
    if (what.clip) await request(`/api/exports/${encodeURIComponent(what.clip)}/publish`, "POST", publish);
    else if (what.segment && format === "copy") await request(`/api/segments/${encodeURIComponent(what.segment)}/publish`, "POST", publish);
    else {
      const body = { station_id: what.station, start_time: new Date(what.start).toISOString(), end_time: new Date(what.end).toISOString(), title: publish.title.slice(0, 256), format, publish };
      if (!$("upload-bitrate-field").hidden) body.bitrate = $("upload-bitrate").value;
      await request("/api/exports/slice", "POST", body);
    }
    $("upload-dialog").close();
    showPage("uploads");
    notice(t("The upload is queued. The status shows how far it is."));
    await Promise.all([loadUploads(), loadClips(1), loadPublishing()]);
  } catch (err) { $("upload-message").textContent = err.message; } finally { $("upload-send").disabled = false; }
});

// ---- Chosen part of the Listen page ----

function chosenPart() {
  const part = timelineSelection();
  if (!part) throw new Error(t("Choose a part first: drag over the timeline, or press Set start here and Set end here."));
  return part;
}

$("part-upload").addEventListener("click", () => {
  try {
    const part = chosenPart();
    openUploadDialog({ station: Number($("station-select").value), start: Math.ceil(part.start), end: Math.floor(part.end) });
  } catch (err) { notice(err.message); }
});
$("part-save").addEventListener("click", () => {
  try {
    const part = chosenPart();
    setInstantInput($("clip-start"), part.start);
    setInstantInput($("clip-end"), part.end);
    $("clip-form").scrollIntoView({ block: "center" });
    $("clip-title").focus();
  } catch (err) { notice(err.message); }
});
