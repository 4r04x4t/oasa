"use strict";
// Data and storage caps (usage-caps): the compact meter in the header, the
// "Data and storage" panel with its meters and, for admins, the edit form.
// It uses the helpers of app.js, which is loaded first.

let usageData = null;

// usageSize shows bytes in binary units, down to bytes.
function usageSize(bytes) {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let value = Number(bytes) || 0;
  let i = 0;
  while (value >= 1024 && i < units.length - 1) { value /= 1024; i++; }
  return i === 0 ? `${value} B` : `${value.toFixed(1)} ${units[i]}`;
}

// parseUsageSize reads "10GiB", "100GB" or a number of bytes; "" is 0 (no
// cap) and an invalid size is null.
function parseUsageSize(text) {
  const value = String(text || "").trim();
  if (!value) return 0;
  const match = /^([0-9]+(?:\.[0-9]+)?)\s*(TiB|GiB|MiB|KiB|TB|GB|MB|KB|B)?$/.exec(value);
  if (!match) return null;
  const scale = { TiB: 2 ** 40, GiB: 2 ** 30, MiB: 2 ** 20, KiB: 2 ** 10, TB: 1e12, GB: 1e9, MB: 1e6, KB: 1e3, B: 1 }[match[2] || "B"];
  return Math.round(Number(match[1]) * scale);
}

// exactSize writes a cap so that saving it again keeps it unchanged.
function exactSize(bytes) {
  for (const [unit, scale] of [["TiB", 2 ** 40], ["GiB", 2 ** 30], ["TB", 1e12], ["GB", 1e9], ["MiB", 2 ** 20], ["MB", 1e6]]) {
    if (bytes >= scale && bytes % scale === 0) return `${bytes / scale}${unit}`;
  }
  return String(bytes);
}

// usageMeterLabel names a meter like the server's alerts do.
function usageMeterLabel(m) {
  const dest = destinationName(m.destination || "");
  return ({
    local: t("Local storage"),
    station_storage: t("Local storage of {name}", { name: m.name }),
    station_in: t("Incoming data of {name} this month", { name: m.name }),
    data_in: t("Incoming data this month"),
    data_out: t("Outgoing data this month"),
    dest_stored: t("Bytes stored at {destination}", { destination: dest }),
    dest_class_a: t("Class A operations at {destination} this month", { destination: dest }),
    dest_class_b: t("Class B operations at {destination} this month", { destination: dest }),
    dest_upload: t("Bytes uploaded to {destination} this month", { destination: dest }),
  })[m.kind] || m.id;
}

const usageActions = { stop: "Stop: refuse new recordings and clips", "delete-oldest": "Remove oldest verified local copies",
  offload: "Move the oldest segments to the offload destination" };
const usageCategoryLabels = { recordings: "Recordings", metadata: "Title logs", exports: "Clips and exports", day_files: "Day files and indexes",
  backups: "Backups", epg: "Programme guide", database: "Database", other: "Other" };
const usageSourceLabels = { streams: "streams", finder: "stream finder", epg: "programme guide", observer: "Icecast observer",
  destinations: "storage destinations", uploads: "uploads", web: "web interface and downloads", telegram: "Telegram files" };

// meterCell shows used of cap with a <meter>, or only the use without a cap.
function meterCell(row, amount, format) {
  const td = cell(row, "");
  if (amount.cap > 0) {
    const meter = document.createElement("meter");
    meter.min = 0;
    meter.max = 100;
    meter.low = 80;
    meter.high = 95;
    meter.optimum = 0;
    meter.value = Math.min(amount.percent, 100);
    td.append(meter, `${amount.percent.toFixed(1)}%`);
  } else {
    td.textContent = t("no cap");
  }
  return td;
}

function usageRow(rows, label, amount, format, extra) {
  const row = document.createElement("tr");
  cell(row, label);
  const used = cell(row, format(amount.used));
  if (extra) {
    const detail = document.createElement("div");
    detail.className = "muted";
    detail.textContent = extra;
    used.appendChild(detail);
  }
  cell(row, amount.cap > 0 ? format(amount.cap) : "—");
  meterCell(row, amount, format);
  rows.appendChild(row);
}

function partsText(parts) {
  return Object.entries(parts || {}).filter(([, n]) => n > 0).map(([k, n]) => `${t(usageSourceLabels[k] || k)}: ${usageSize(n)}`).join("; ");
}

async function loadUsage() {
  const data = await request("/api/usage");
  usageData = data;
  // The compact header meter appears when any cap passes 80 %.
  const header = $("usage-meter");
  const top = (data.meters || []).reduce((best, m) => (!best || m.percent > best.percent ? m : best), null);
  header.hidden = !data.header || !top;
  if (data.header && top) {
    header.textContent = t("Data and storage: {what} at {percent}%", { what: usageMeterLabel(top), percent: Math.floor(top.percent) });
    header.classList.toggle("full", top.level >= 100);
  }
  const caps = data.caps || {};
  const period = data.period || {};
  const summary = [t("The data caps reset in {days} days (on day {day} of the month, UTC); the destination counts on the 1st.",
    { days: period.days_until_reset, day: caps.reset_day })];
  if (caps.storage_cap_bytes) {
    summary.push(t("At the storage cap: {action}.", { action: t(usageActions[caps.storage_action] || caps.storage_action) }));
    if (caps.storage_action === "delete-oldest" && !caps.retention_delete) summary.push(t("Deleting needs OASA_RETENTION_DELETE=true; until then new recordings are refused instead."));
    if (caps.storage_action === "delete-oldest") summary.push(t("Without enough verified offloaded copies, new recordings are refused and storage may fill."));
    if (caps.storage_action === "offload" && !caps.offload_configured) summary.push(t("Offload is not configured; new recordings are refused instead."));
  }
  if (caps.data_cap_in_bytes) summary.push(t(caps.enforce === "stop" ? "At the incoming data cap running recorders stop." : "At the incoming data cap no new recorder starts."));
  if (data.outbound_blocked) summary.push(t("The outgoing data cap is reached: uploads wait and downloads larger than 1 MiB are refused."));
  $("usage-summary").textContent = summary.join(" ");
  const rows = $("usage-rows");
  rows.replaceChildren();
  const local = data.local || {};
  usageRow(rows, t("Local storage"), local.total, usageSize, local.measured_at ? t("measured {time}", { time: new Date(local.measured_at).toLocaleString() }) : "");
  usageRow(rows, t("Incoming data this month"), data.data.in, usageSize, partsText(data.data.in.parts));
  usageRow(rows, t("Outgoing data this month"), data.data.out, usageSize, partsText(data.data.out.parts));
  if (data.neurons) {
    const b = data.neurons.budget;
    usageRow(rows, t("Workers AI Neurons today (shared by transcription and language models)"), { used: b.used, cap: b.limit, percent: data.neurons.percent },
      (n) => Math.round(n).toLocaleString(), t("resets at {time}", { time: new Date(b.reset_at).toLocaleString() }));
  }
  const admin = currentUser && currentUser.role === "admin";
  $("usage-categories-wrap").hidden = !admin || !local.total.parts;
  $("usage-stations-wrap").hidden = !admin;
  $("usage-destinations-wrap").hidden = !admin;
  $("usage-edit").hidden = !admin;
  if (!admin) return;
  const categories = $("usage-categories");
  categories.replaceChildren();
  for (const [kind, n] of Object.entries(local.total.parts || {})) {
    const row = document.createElement("tr");
    cell(row, t(usageCategoryLabels[kind] || kind));
    cell(row, usageSize(n));
    categories.appendChild(row);
  }
  const stations = $("usage-stations");
  stations.replaceChildren();
  for (const st of data.stations || []) {
    const row = document.createElement("tr");
    cell(row, st.name);
    meterCell(row, st.storage).prepend(usageSize(st.storage.used) + " ");
    cell(row, st.storage.cap ? usageSize(st.storage.cap) : "—");
    cell(row, st.storage_action ? t(usageActions[st.storage_action]) : t("Same as the global action"));
    meterCell(row, st.data_in).prepend(usageSize(st.data_in.used) + " ");
    cell(row, st.data_in.cap ? usageSize(st.data_in.cap) : "—");
    stations.appendChild(row);
  }
  const dests = $("usage-destinations");
  dests.replaceChildren();
  for (const d of data.destinations || []) {
    if (!d.configured) continue;
    const row = document.createElement("tr");
    cell(row, d.label || destinationName(d.name));
    const ops = (a) => a ? `${Number(a.used).toLocaleString()}${a.cap ? " / " + Number(a.cap).toLocaleString() : ""}` : "—";
    cell(row, `${usageSize(d.stored.used)}${d.stored.cap ? " / " + usageSize(d.stored.cap) : ""}`);
    cell(row, ops(d.class_a));
    cell(row, ops(d.class_b));
    cell(row, `${usageSize(d.upload.used)}${d.upload.cap ? " / " + usageSize(d.upload.cap) : ""}`);
    const state = [d.blocked ? t("uploads held: a cap is reached") : t("within the caps")];
    if (d.preset) state.push(t("preset {name}", { name: d.preset }));
    if (d.reconciled) state.push(t("listed {time}: {objects} objects, {size}", { time: new Date(d.reconciled.at).toLocaleString(), objects: d.reconciled.objects, size: usageSize(d.reconciled.listed_bytes) }));
    cell(row, state.join("; "));
    dests.appendChild(row);
  }
  fillUsageForm(data);
}

// usageValue is what a field of the form saves.
function usageValue(input) {
  return input.type === "checkbox" ? String(input.checked) : input.value.trim();
}

function fillUsageForm(data) {
  const form = $("usage-form");
  if (formInUse(form)) return;
  const values = data.settings || {};
  for (const input of form.querySelectorAll("[data-usage-key]")) {
    const key = input.dataset.usageKey;
    if (input.type === "checkbox") input.checked = values[key] === "true";
    else input.value = values[key] || "";
    input.dataset.filled = usageValue(input);
    input.disabled = (data.locked || []).includes(key);
  }
  const s3 = (data.destinations || []).find((d) => d.name === "s3");
  $("usage-s3-suggestion").hidden = !(s3 && s3.suggested_preset === "r2-free" && values.OASA_S3_CAP_PRESET !== "r2-free");
  const select = $("usage-station");
  const chosen = select.value;
  select.replaceChildren(new Option(t("No station change"), ""));
  for (const st of data.stations || []) select.appendChild(new Option(st.name, String(st.station_id)));
  select.value = chosen;
  fillUsageStation();
}

function fillUsageStation() {
  const id = Number($("usage-station").value);
  const st = usageData && (usageData.stations || []).find((s) => s.station_id === id);
  for (const field of ["usage-station-cap", "usage-station-action", "usage-station-in"]) $(field).disabled = !st;
  $("usage-station-cap").value = st && st.storage.cap ? exactSize(st.storage.cap) : "";
  $("usage-station-action").value = st ? st.storage_action : "";
  $("usage-station-in").value = st && st.data_in.cap ? exactSize(st.data_in.cap) : "";
}

$("usage-station").addEventListener("change", fillUsageStation);
$("usage-s3-suggestion").addEventListener("click", () => {
  $("usage-s3-preset").value = "r2-free";
  $("usage-s3-preset").dispatchEvent(new Event("change", { bubbles: true }));
});

$("usage-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  try {
    const values = {};
    for (const input of $("usage-form").querySelectorAll("[data-usage-key]")) {
      if (input.disabled) continue;
      const value = usageValue(input);
      if (value !== input.dataset.filled) {
        values[input.dataset.usageKey] = value;
      }
    }
    const body = { settings: values, stations: [], password: $("usage-password").value };
    const id = Number($("usage-station").value);
    if (id) {
      const cap = parseUsageSize($("usage-station-cap").value);
      const dataIn = parseUsageSize($("usage-station-in").value);
      if (cap === null || dataIn === null) throw new Error(t("Write sizes like 10GiB or 100GB."));
      body.stations.push({ station_id: id, storage_cap_bytes: cap, storage_cap_action: $("usage-station-action").value, data_cap_in_bytes: dataIn });
    }
    await request("/api/usage/caps", "POST", body);
    // With the focus still in the form it is not filled again: what was saved
    // is its new starting point.
    for (const input of $("usage-form").querySelectorAll("[data-usage-key]")) {
      if (input.dataset.usageKey in values) input.dataset.filled = values[input.dataset.usageKey];
    }
    $("usage-password").value = "";
    delete $("usage-form").dataset.unsaved;
    notice(t("The caps are saved and apply now."));
    await loadUsage();
    // The list of all settings shows the caps, too.
    await loadSettings();
  } catch (err) {
    notice(err.message);
  }
});
