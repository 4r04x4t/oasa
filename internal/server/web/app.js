"use strict";

const $ = (id) => document.getElementById(id);
let authenticated = false;
let playback = null;
let playGeneration = 0;
let lastTrackSecond = -1;
let polling = false;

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
    throw new Error(data.detail || `Kérés sikertelen (${response.status}).`);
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

function utcInput(date) {
  const pad = (n) => String(n).padStart(2, "0");
  return `${date.getUTCFullYear()}-${pad(date.getUTCMonth() + 1)}-${pad(date.getUTCDate())}T${pad(date.getUTCHours())}:${pad(date.getUTCMinutes())}:${pad(date.getUTCSeconds())}.${String(date.getUTCMilliseconds()).padStart(3, "0")}`;
}

function dateISO(value) {
  const date = new Date(value + "Z");
  if (!value || Number.isNaN(date.getTime())) throw new Error("Érvénytelen időpont.");
  return date.toISOString();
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

function describeSource(source) {
  const parts = [source.codec];
  if (source.bit_rate) parts.push(`${Math.round(source.bit_rate / 1000)} kbit/s`);
  if (source.channels) parts.push(source.channels === 1 ? "mono" : `${source.channels} csatorna`);
  if (source.sample_rate) parts.push(`${(source.sample_rate / 1000).toLocaleString("hu-HU")} kHz`);
  const decision = source.decision === "copy" ? "változatlan másolat" : source.decision;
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
    ? "Törlés engedélyezve: a bekapcsolt szabályú állomások régebbi felvételei óránként törlődnek."
    : "Csak előnézet: az üzemeltető nem engedélyezte a törlést (OASA_RETENTION_DELETE), ezért semmi nem törlődik.";
  if (data.deleted_files) mode += ` Eddig ${data.deleted_files} fájl törölve, ${formatBytes(data.freed_bytes)} felszabadítva.`;
  if (data.last_pass && data.last_pass.failed) mode += " Az utolsó futás hibával zárult; részletek a szervernaplóban.";
  $("retention-mode").textContent = mode;
  const rows = $("retention-rows");
  rows.replaceChildren();
  for (const station of data.stations) {
    const row = document.createElement("tr");
    cell(row, station.name);
    cell(row, `${station.keep_days} nap, ${station.enabled ? "bekapcsolva" : "kikapcsolva"}`);
    cell(row, station.candidates ? `${station.candidates} szegmens, ${formatBytes(station.candidate_bytes)} (${formatDay(station.oldest_start)} – ${formatDay(station.newest_end)})` : "nincs");
    cell(row, station.protected ? `${station.protected} szegmens, ${formatBytes(station.protected_bytes)}` : "–");
    const notes = [];
    if (!station.enabled && station.candidates) notes.push("bekapcsolás esetén törlődne");
    if (station.missing_files) notes.push(`${station.missing_files} hiányzó fájl (nem törli az indexből)`);
    if (station.skipped) notes.push(`${station.skipped} kihagyva`);
    cell(row, notes.join("; ") || "–");
    rows.appendChild(row);
  }
}

async function loadStations() {
  const data = await request("/api/stations");
  const rows = $("station-rows");
  updateOptions($("station-select"), data.stations.map((station) => [String(station.id), station.name]));
  if (rows.contains(document.activeElement)) return;
  rows.replaceChildren();
  for (const station of data.stations) {
    const row = document.createElement("tr");
    cell(row, station.name);
    const status = cell(row, station.recorder_error || station.recorder_state || "ismeretlen");
    if (station.source) {
      const source = document.createElement("small");
      source.className = "source-format";
      source.textContent = ` Forrás: ${describeSource(station.source)}`;
      status.appendChild(source);
    }
    const track = station.current_track && station.current_track.raw_text;
    cell(row, track || (station.metadata_error ? `Nem elérhető: ${station.metadata_error}` : "Ismeretlen"));
    const actions = cell(row, "");
    actions.appendChild(button(station.is_recording ? "Leállítás" : "Indítás", async () => {
      await request(`/api/stations/${station.id}/${station.is_recording ? "stop" : "start"}`, "POST", {});
      notice("A művelet elfogadva.");
      await loadStations();
    }));
    const profile = document.createElement("select");
    profile.setAttribute("aria-label", `${station.name} rögzítési profil`);
    for (const [value, label] of [["legacy", "Egyéni beállítás"], ["auto", "Automatikus (eredeti, ha lehet)"], ["auto-compact", "Automatikus, helytakarékos"], ["copy", "Eredeti"], ["music-64", "Zene 64k"], ["music-96", "Zene 96k"], ["music-128", "Zene 128k"], ["speech-mono-24", "Beszéd 24k"], ["speech-mono-32", "Beszéd 32k"]]) {
      const option = document.createElement("option");
      option.value = value;
      option.textContent = label;
      profile.appendChild(option);
    }
    profile.value = station.profile;
    actions.append(profile, button("Profil mentése", async () => {
      await request(`/api/stations/${station.id}/profile`, "POST", { profile: profile.value });
      notice("A profil mentve. A módosításhoz a rögzítésnek állnia kell.");
      await loadStations();
    }));
    actions.appendChild(button("Szerkesztés", () => {
      const form = $("station-form");
      form.dataset.edit = String(station.id);
      for (const key of ["name", "slug", "stream_url", "description", "mode", "transcode_codec", "bitrate", "segment_minutes", "retention_days"]) {
        form.elements[key].value = station[key];
      }
      form.elements.auto_start.checked = station.auto_start;
      form.elements.retention_enabled.checked = station.retention_enabled;
      form.dataset.retentionWas = station.retention_enabled ? "1" : "";
      form.elements.slug.readOnly = true;
      $("station-details").open = true;
      form.elements.name.focus();
    }));
    rows.appendChild(row);
  }
}

async function loadTimeline() {
  const station = $("station-select").value;
  if (!station) throw new Error("Válasszon állomást.");
  const params = new URLSearchParams({ station_id: station });
  if ($("day").value) params.set("date", $("day").value);
  const data = await request(`/api/timeshift/timeline?${params}`);
  updateOptions($("publish-segment"), data.segments.filter((segment) => segment.publishable)
    .map((segment) => [String(segment.id), `${segment.start_time} – ${segment.end_time}`]));
  const txtParams = new URLSearchParams(params);
  txtParams.set("format", "txt");
  const csvParams = new URLSearchParams(params);
  csvParams.set("format", "csv");
  $("tracks-txt").href = `/api/timeshift/tracks/export?${txtParams}`;
  $("tracks-csv").href = `/api/timeshift/tracks/export?${csvParams}`;
  $("timeline-summary").textContent = `${data.total_segments} szegmens; ${Math.round(data.total_duration_sec)} másodperc.`;
  const segmentRows = $("segment-rows");
  segmentRows.replaceChildren();
  for (const segment of data.segments) {
    const start = new Date(segment.start_time);
    const end = new Date(segment.end_time);
    const row = document.createElement("tr");
    cell(row, segment.start_time);
    cell(row, segment.end_time);
    const actions = cell(row, "");
    if (!Number.isNaN(start.getTime()) && !Number.isNaN(end.getTime())) {
      actions.append(button("Lejátszás", () => { $("play-time").value = utcInput(start); }),
        button("Kezdet", () => { $("clip-start").value = utcInput(start); }),
        button("Vég", () => { $("clip-end").value = utcInput(end); }));
    }
    segmentRows.appendChild(row);
  }
  const rows = $("track-rows");
  rows.replaceChildren();
  for (const track of data.tracks) {
    const date = new Date(track.timestamp_epoch * 1000);
    const row = document.createElement("tr");
    cell(row, Number.isNaN(date.getTime()) ? track.timestamp : date.toISOString());
    cell(row, track.raw_text || "Ismeretlen");
    const actions = cell(row, "");
    if (!Number.isNaN(date.getTime())) {
      actions.append(button("Kezdet", () => { $("clip-start").value = utcInput(date); }),
        button("Vég", () => { $("clip-end").value = utcInput(date); }),
        button("Lejátszás", () => { $("play-time").value = utcInput(date); }));
    }
    rows.appendChild(row);
  }
  if (data.tracks_truncated) notice("A műsorlista az első 1000 megjelenített elemre korlátozódik.");
}

async function playAt(target) {
  const station = $("station-select").value;
  if (!station) throw new Error("Válasszon állomást.");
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
    audio.play().catch(() => notice("A lejátszás indításához használja a hanglejátszó gombját."));
  };
  audio.load();
  showTrack(result);
}

function showTrack(result) {
  const raw = result.track && result.track.raw_text;
  const text = raw ? `Lejátszott műsor: ${raw}` : "A lejátszott műsor címe ismeretlen.";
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
    cell(row, job.error_msg || job.status);
    const actions = cell(row, "");
    if (job.status === "completed") {
      available.push([job.id, job.title || job.output_filename || job.id]);
      const link = document.createElement("a");
      link.href = `/api/exports/${encodeURIComponent(job.id)}/download`;
      link.textContent = "Letöltés";
      actions.append(link, " ", button("Megosztás (24 óra)", async () => {
        const share = await request(`/api/exports/${encodeURIComponent(job.id)}/share`, "POST", { ttl_seconds: 86400 });
        const link = document.createElement("a");
        link.href = new URL(share.path, location.origin).href;
        link.textContent = link.href;
        $("share-result").replaceChildren("Megosztható link: ", link);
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
  $("transcript-engines").textContent = engines.length === 0 ? "Átírás nincs beállítva."
    : `Elérhető: ${engines.map((engine) => engine.external ? "külső szolgáltató" : "helyi (a hang nem hagyja el a gépet)").join(", ")}.`;
  updateOptions($("transcript-engine"), engines.map((engine) => [engine.name, engine.external ? "Külső szolgáltató" : "Helyi"]));
  $("transcript-warning").hidden = !engines.some((engine) => engine.name === $("transcript-engine").value && engine.external);
  const rows = $("transcript-rows");
  if (rows.contains(document.activeElement)) return;
  rows.replaceChildren();
  for (const job of data.jobs) {
    const row = document.createElement("tr");
    cell(row, `${job.start_time.replace("T", " ").slice(0, 19)} – ${job.end_time.replace("T", " ").slice(11, 19)}`);
    cell(row, job.engine === "local" ? "Helyi" : "Külső");
    const progress = job.status === "completed" ? "kész" : `${job.status} (${job.chunks_done}/${job.chunks_total})`;
    cell(row, job.error ? `${progress}: ${job.error}` : progress);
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
      actions.append(button("Folytatás", async () => {
        if (job.engine !== "local" && !confirm("A folytatás ismét elküldi a hangot a külső szolgáltatónak. Folytatja?")) return;
        await request(`/api/transcripts/${encodeURIComponent(job.id)}/resume`, "POST", {});
        await loadTranscripts();
      }));
    }
    if (job.status !== "running") {
      actions.append(button("Törlés", async () => {
        if (!confirm("Törli az átiratot? A hangfelvétel megmarad.")) return;
        await request(`/api/transcripts/${encodeURIComponent(job.id)}`, "DELETE");
        await loadTranscripts();
      }));
    }
    rows.appendChild(row);
  }
}

async function loadPublishing() {
  const data = await request("/api/archiveorg/jobs");
  $("publish-state").textContent = data.configured ? "A közzététel be van állítva." : "Az Archive.org nincs beállítva a szerveren.";
  for (const field of $("publish-form").querySelectorAll("input,textarea,select,button")) field.disabled = !data.configured;
  const rows = $("publish-rows");
  rows.replaceChildren();
  for (const job of data.jobs) {
    const row = document.createElement("tr");
    cell(row, job.item_id);
    cell(row, job.title);
    cell(row, job.error ? `${job.status}: ${job.error}` : job.status);
    rows.appendChild(row);
  }
}

async function loadHealth() {
  const data = await request("/api/health");
  let text = "A szolgáltatás elérhető.";
  if (data.storage_status === "unknown") text += " A szabad tárhely nem ellenőrizhető.";
  else {
    text += ` Szabad tárhely: ${formatBytes(data.storage_free_bytes)} (minimum ${formatBytes(data.storage_min_free_bytes)})`;
    if (data.storage_status === "low") text += " – kevés tárhely!";
    if (typeof data.storage_hours_left === "number") {
      const days = data.storage_hours_left / 24;
      text += `; a jelenlegi ütemmel ${days >= 2 ? `kb. ${Math.floor(days)} nap` : `kb. ${Math.floor(data.storage_hours_left)} óra`} múlva éri el a minimumot`;
      if (data.storage_status === "warning") text += " – figyelmeztetés!";
    }
    text += ".";
  }
  const stale = (data.stations || []).filter((station) => station.state === "stale");
  if (data.recording_status === "degraded") text += ` Figyelem: nincs új lezárt szegmens: ${stale.map((station) => station.name).join(", ")}.`;
  else if (data.recording_status === "starting") text += " A rögzítés indul, még nincs új lezárt szegmens.";
  else if (data.recording_status === "ok") text += " A rögzítés új szegmenseket készít.";
  else if (data.recording_status === "unknown") text += " A rögzítés haladása nem ellenőrizhető.";
  if ($("health").textContent !== text) $("health").textContent = text;
}

async function refresh() {
  if (!authenticated || polling) return;
  polling = true;
  try { await Promise.all([loadStations(), loadClips(), loadPublishing(), loadHealth(), loadTranscripts()]); }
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
    $("identity").textContent = `Bejelentkezve: ${data.user.identifier}`;
    $("login-section").hidden = true;
    $("app").hidden = false;
    authenticated = true;
    notice("");
    await refresh();
    await applyStationLink();
  } catch (err) { notice(err.message); }
});

$("logout").addEventListener("click", async () => {
  try { await request("/api/auth/logout", "POST", {}); showLogin(); notice("Kijelentkezett."); }
  catch (err) { notice(err.message); }
});

$("credentials-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    await request("/api/auth/credentials", "POST", { current_password: $("current-password").value,
      new_identifier: $("new-identifier").value, new_password: $("new-password").value });
    event.currentTarget.reset();
    showLogin();
    notice("A belépési adatok megváltoztak; jelentkezzen be újra.");
  } catch (err) { notice(err.message); }
});

function describeCandidate(c) {
  const parts = [];
  parts.push({ audio: "hangfolyam", hls: "HLS", playlist: "lejátszási lista", page: "weboldal" }[c.kind] || "ismeretlen");
  if (c.codec) parts.push(c.codec.toUpperCase());
  const rate = c.bit_rate || c.directory_bit_rate;
  if (rate) parts.push(`${Math.round(rate / 1000)} kbit/s${c.bit_rate ? "" : " (címtár szerint)"}`);
  if (c.channels) parts.push(c.channels === 1 ? "mono" : c.channels === 2 ? "sztereó" : `${c.channels} csatorna`);
  if (c.sample_rate) parts.push(`${c.sample_rate / 1000} kHz`);
  if (c.verified) parts.push(c.live ? "élő, ellenőrizve" : "ellenőrizve");
  if (c.country) parts.push(c.country);
  parts.push(`forrás: ${c.found}`);
  return parts.join(" · ");
}

function showFinderResult(data) {
  const box = $("finder-results");
  box.replaceChildren();
  for (const text of data.notes || []) {
    const p = document.createElement("p");
    p.textContent = text;
    box.appendChild(p);
  }
  if (!data.candidates.length) {
    const p = document.createElement("p");
    p.textContent = "Nincs találat.";
    box.appendChild(p);
  }
  const list = document.createElement("ul");
  list.className = "finder-list";
  for (const c of data.candidates) {
    const item = document.createElement("li");
    const title = document.createElement("strong");
    title.textContent = c.name || new URL(c.url).hostname;
    const address = document.createElement("code");
    address.textContent = c.url;
    const details = document.createElement("small");
    details.textContent = describeCandidate(c) + (c.problem ? ` · ${c.problem}` : "");
    item.append(title, " ", address, details);
    if (c.verified) {
      item.appendChild(button("Használat", () => {
        const form = $("station-form");
        form.elements.stream_url.value = c.url;
        if (!form.elements.name.value && c.name) form.elements.name.value = c.name;
        notice("A stream címe beírva; mentse az állomást.");
        form.elements.stream_url.focus();
      }));
    }
    if (c.homepage) {
      const link = document.createElement("a");
      link.href = c.homepage;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = "Állomás oldala";
      item.appendChild(link);
    }
    list.appendChild(item);
  }
  box.appendChild(list);
  if (data.links && data.links.length) {
    const p = document.createElement("p");
    p.textContent = "Kézi keresés a böngészőben: ";
    data.links.forEach((entry, index) => {
      const link = document.createElement("a");
      link.href = entry.url;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = entry.name;
      if (index) p.append(" · ");
      p.appendChild(link);
    });
    box.appendChild(p);
  }
}

async function runFinder(mode) {
  const value = $("finder-input").value.trim();
  if (!value) throw new Error("Adjon meg egy weboldalt vagy állomásnevet.");
  const asPage = mode === "page" || (mode === "auto" && /^https?:\/\//i.test(value));
  if (asPage && !/^https?:\/\//i.test(value)) throw new Error("A weboldal címe http:// vagy https:// kezdetű legyen.");
  const buttons = [$("finder-page"), $("finder-search")];
  buttons.forEach((b) => { b.disabled = true; });
  $("finder-results").textContent = "Keresés folyamatban; ez fél percig is eltarthat…";
  try {
    showFinderResult(await request("/api/stream-finder", "POST", asPage ? { page_url: value } : { query: value }));
  } catch (err) {
    $("finder-results").textContent = "";
    throw err;
  } finally {
    buttons.forEach((b) => { b.disabled = false; });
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
    const retention = data.has("retention_enabled");
    if (retention && !form.dataset.retentionWas &&
        !confirm(`A(z) ${data.get("retention_days")} napnál régebbi felvételek törölhetők lesznek, ha az üzemeltető engedélyezte a törlést. A törlés nem visszavonható. Folytatja?`)) return;
    await request(editing ? `/api/stations/${editing}/settings` : "/api/stations", "POST", {
      name: data.get("name"), slug: data.get("slug"), stream_url: data.get("stream_url"), description: data.get("description"),
      mode: data.get("mode"), transcode_codec: data.get("transcode_codec"), bitrate: data.get("bitrate"),
      segment_minutes: Number(data.get("segment_minutes")), retention_days: Number(data.get("retention_days")),
      auto_start: data.has("auto_start"), retention_enabled: retention
    });
    resetStationForm();
    notice(editing ? "Az állomás mentve; a módosítás a következő indításkor lép életbe." : "Az állomás mentve; a rögzítés külön indítható.");
    await loadStations();
  } catch (err) { notice(err.message); }
});

function resetStationForm() {
  const form = $("station-form");
  form.reset();
  delete form.dataset.edit;
  delete form.dataset.retentionWas;
  form.elements.slug.readOnly = false;
}
$("station-cancel").addEventListener("click", resetStationForm);
$("load-retention").addEventListener("click", () => loadRetention().catch((err) => notice(err.message)));
$("retention-details").addEventListener("toggle", () => {
  if ($("retention-details").open) loadRetention().catch((err) => notice(err.message));
});

$("load-timeline").addEventListener("click", () => { loadTimeline().catch((err) => notice(err.message)); });
$("station-select").addEventListener("change", () => {
  playGeneration++;
  playback = null;
  updateOptions($("publish-segment"), []);
  $("audio").pause();
  $("playing-track").textContent = "A lejátszott műsor címe ismeretlen.";
  $("track-rows").replaceChildren();
  $("segment-rows").replaceChildren();
  $("tracks-txt").removeAttribute("href");
  $("tracks-csv").removeAttribute("href");
  $("timeline-summary").textContent = "";
});
$("play").addEventListener("click", () => {
  try { playAt(dateISO($("play-time").value)).catch((err) => notice(err.message)); }
  catch (err) { notice(err.message); }
});
$("audio").addEventListener("timeupdate", updatePlayingTrack);
$("audio").addEventListener("error", () => { if (playback) notice("A hangszegmens nem játszható le."); });
$("audio").addEventListener("ended", () => {
  if (playback) playAt(playback.end).catch(() => notice("Az archívum itt véget ér vagy hiány van benne."));
});

$("clip-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const start = dateISO($("clip-start").value);
    const end = dateISO($("clip-end").value);
    if (Date.parse(end) <= Date.parse(start)) throw new Error("A vég legyen később, mint a kezdet.");
    await request("/api/exports/slice", "POST", { station_id: Number($("station-select").value), start_time: start,
      end_time: end, title: $("clip-title").value, format: $("clip-format").value });
    notice("A részlet bekerült a feldolgozási sorba.");
    await loadClips();
  } catch (err) { notice(err.message); }
});

$("transcript-engine").addEventListener("change", () => loadTranscripts().catch((err) => notice(err.message)));

$("transcript-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const start = dateISO($("transcript-start").value);
    const end = dateISO($("transcript-end").value);
    if (Date.parse(end) <= Date.parse(start)) throw new Error("A vég legyen később, mint a kezdet.");
    const engine = $("transcript-engine").value;
    const external = !$("transcript-warning").hidden;
    if (external && !confirm("A kijelölt hang a külső szolgáltatóhoz kerül. Folytatja?")) return;
    await request("/api/transcripts", "POST", { station_id: Number($("station-select").value), start_time: start,
      end_time: end, language: $("transcript-language").value, engine });
    notice("Az átirat bekerült a feldolgozási sorba.");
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
    if (!selected) throw new Error("Válasszon közzétehető hanganyagot.");
    const path = segment ? `/api/segments/${encodeURIComponent(selected)}/publish` : `/api/exports/${encodeURIComponent(selected)}/publish`;
    await request(path, "POST", {
      item_id: $("publish-item").value, title: $("publish-title").value,
      description: $("publish-description").value, rights_confirmed: $("publish-rights").checked
    });
    $("publish-rights").checked = false;
    notice("A nyilvános feltöltés bekerült a sorba.");
    await loadPublishing();
  } catch (err) { notice(err.message); }
});

$("day").value = new Date().toISOString().slice(0, 10);
request("/api/auth/me").then((data) => {
  authenticated = true;
  $("login-section").hidden = true;
  $("app").hidden = false;
  $("identity").textContent = `Bejelentkezve: ${data.user.identifier}`;
  return refresh().then(applyStationLink);
}).catch((err) => { if (err.message !== "Bejelentkezés szükséges") notice(err.message); });
setInterval(refresh, 10000);
