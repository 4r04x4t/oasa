"use strict";
// The pages of the interface (Stations, Listen, Uploads, Search, Settings) and
// the groups of the settings page. The address names them (#listen,
// #setup-telegram), so the browser's Back button and bookmarks work. Runs after
// app.js and uses its helpers.

const pageNames = ["stations", "listen", "uploads", "search", "setup"];

// The settings page: its groups, the setting groups of the server that each
// shows, and whether users who are not administrators see it. A setting group
// that is not listed here is shown under "general".
const setupTabs = [
  { id: "archiveorg", label: "Archive.org", groups: ["Archive.org"] },
  { id: "telegram", label: "Telegram", groups: ["Telegram"] },
  { id: "recording", label: "Recording and server load", groups: ["Recording", "Performance", "Stream finder"], all: true },
  { id: "storage", label: "Storage and limits", groups: ["Storage", "Data and storage caps"], all: true },
  { id: "copies", label: "Backups and copies", groups: ["Backups and offload", "Storage destinations"] },
  { id: "guides", label: "Programme guides", groups: ["Programme guide"] },
  { id: "speech", label: "Speech and AI", groups: ["Transcription", "AI"] },
  { id: "servers", label: "Observed servers", groups: ["Observed servers"], all: true },
  { id: "general", label: "General and security", groups: ["General", "Security", "Network"] },
  { id: "manage", label: "Delete, move and log", groups: [] },
  { id: "config", label: "Export and import", groups: [] },
  { id: "account", label: "Login", groups: [], all: true },
];

let currentPage = "stations";
let currentTab = "";

function visibleTabs() { return setupTabs.filter((tab) => tab.all || isAdmin()); }

function tabOfGroup(group) { return (setupTabs.find((tab) => tab.groups.includes(group)) || setupTabs.find((tab) => tab.id === "general")).id; }

// showPage shows a page, or a group of the settings page.
function showPage(name, tab) {
  if (!pageNames.includes(name)) name = "stations";
  const changed = name !== currentPage;
  currentPage = name;
  for (const page of document.querySelectorAll(".page")) page.hidden = page.dataset.page !== name;
  for (const link of $("menu").children) {
    if (link.dataset.page === name) link.setAttribute("aria-current", "page"); else link.removeAttribute("aria-current");
  }
  if (name === "setup") showTab(tab || currentTab);
  else for (const details of setupDetails()) details.open = false;
  const address = "#" + (name === "setup" ? `setup-${currentTab}` : name);
  if (location.hash !== address) history.pushState(null, "", location.pathname + location.search + address);
  if (changed) window.scrollTo(0, 0);
  markScrollable();
  if (name === "listen" && authenticated && $("station-select").value && !lastTimeline) loadTimeline().catch((err) => notice(err.message));
}

function setupDetails() {
  return ["settings-details", "capacity-details", "retention-details", "backup-details", "epg-details", "observer-details", "config-details"].map($);
}

function showTab(id) {
  const tabs = visibleTabs();
  const tab = tabs.find((other) => other.id === id) || tabs[0];
  currentTab = tab.id;
  for (const el of $("setup-tabs").children) el.setAttribute("aria-current", String(el.dataset.tab === currentTab));
  for (const panel of document.querySelectorAll("#setup-panels > .panel")) {
    const settings = panel.id === "settings-section";
    panel.hidden = settings ? !isAdmin() || tab.groups.length === 0 : panel.dataset.tabs !== currentTab;
  }
  showSettingGroups();
  // Opening a part loads it, and only open parts are refreshed.
  for (const details of setupDetails()) details.open = Boolean(details.closest(".panel") && !details.closest(".panel").hidden && !details.hidden);
}

function showSettingGroups() {
  for (const group of $("settings-groups").children) group.hidden = tabOfGroup(group.dataset.group) !== currentTab;
}

function drawSetupTabs() {
  $("setup-tabs").replaceChildren(...visibleTabs().map((tab) => {
    const el = button(t(tab.label), () => showPage("setup", tab.id));
    el.dataset.tab = tab.id;
    return el;
  }));
}

function pageFromAddress() {
  const [name, ...rest] = location.hash.slice(1).split("-");
  return [name, rest.join("-")];
}

// openPages shows the interface after the login.
function openPages() {
  $("menu").hidden = false;
  $("logout").hidden = false;
  $("identity").hidden = false;
  drawSetupTabs();
  const [name, tab] = pageFromAddress();
  // A shared link names a station and opens the Listen page.
  showPage(new URLSearchParams(location.search).has("station") && !name ? "listen" : name, tab);
}

function closePages() {
  for (const id of ["menu", "logout", "identity", "upload-status", "usage-meter"]) $(id).hidden = true;
  $("player").hidden = true;
  for (const dialog of document.querySelectorAll("dialog[open]")) dialog.close();
}

for (const link of $("menu").children) link.addEventListener("click", () => { showPage(link.dataset.page); $("main").focus({ preventScroll: true }); });
window.addEventListener("popstate", () => { if (authenticated) showPage(...pageFromAddress()); });
window.addEventListener("hashchange", () => { if (authenticated) showPage(...pageFromAddress()); });

// Tables that are wider than the screen can be scrolled with the keyboard.
function markScrollable() {
  for (const wrap of document.querySelectorAll(".table-wrap")) {
    if (wrap.scrollWidth > wrap.clientWidth + 1) wrap.tabIndex = 0; else wrap.removeAttribute("tabindex");
  }
}
window.addEventListener("resize", markScrollable);

// ---- Unsaved settings ----

function changedSettings() {
  return Array.from($("settings-groups").querySelectorAll("[data-key]")).filter((input) => input.value !== input.dataset.initial)
    .concat(Array.from($("settings-groups").querySelectorAll("[data-clear]")).filter((box) => box.checked));
}

// drawSettingChanges says how many settings are typed but not saved.
function drawSettingChanges() {
  const changed = changedSettings();
  const rows = new Set(changed.map((input) => input.closest(".setting")));
  for (const row of $("settings-groups").querySelectorAll(".setting")) row.classList.toggle("changed", rows.has(row));
  const text = rows.size ? t(rows.size === 1 ? "1 change is not saved yet." : "{n} changes are not saved yet.", { n: rows.size }) : t("Everything is saved.");
  if ($("settings-changes").textContent !== text) $("settings-changes").textContent = text;
  $("settings-save").classList.toggle("dirty", rows.size > 0);
  $("settings-undo").hidden = $("settings-submit").hidden = rows.size === 0;
  $("settings-password-field").hidden = !passwordWanted && !Array.from(rows).some((row) => row.dataset.sensitive);
}

// needSettingsPassword asks for the current password when a protected setting
// is saved or reset without it.
let passwordWanted = false;
function needSettingsPassword(keys) {
  const locked = keys.some((key) => { const input = $(`setting-${key}`); return input && input.closest(".setting").dataset.sensitive; });
  if (!locked || $("settings-password").value) return;
  passwordWanted = true;
  drawSettingChanges();
  $("settings-password").focus();
  throw new Error(t("Enter your current password first, then try again."));
}

$("settings-groups").addEventListener("input", drawSettingChanges);
$("settings-groups").addEventListener("change", drawSettingChanges);
$("settings-undo").addEventListener("click", () => {
  for (const input of changedSettings()) if (input.dataset.key) input.value = input.dataset.initial; else input.checked = false;
  drawSettingChanges();
});
window.addEventListener("beforeunload", (event) => { if (authenticated && changedSettings().length) event.preventDefault(); });

// ---- Day of the Listen page ----

function moveDay(days) {
  const day = Date.parse($("day").value + "T00:00:00Z");
  $("day").value = new Date((Number.isFinite(day) ? day : Date.now()) + days * 86400000).toISOString().slice(0, 10);
  loadTimeline().catch((err) => notice(err.message));
}
$("day-back").addEventListener("click", () => moveDay(-1));
$("day-next").addEventListener("click", () => moveDay(1));
$("day").addEventListener("change", () => { if ($("day").value) loadTimeline().catch((err) => notice(err.message)); });
