"use strict";
// The pages of the interface (Stations, Listen, Uploads, Search, Settings) and
// the groups of the settings page. The address names them (#listen,
// #setup-telegram), so the browser's Back button and bookmarks work. Runs after
// app.js and uses its helpers.

const pageNames = ["stations", "listen", "uploads", "search", "setup"];

// The settings page: its groups, the setting groups of the server that each
// shows, and whether users who are not administrators see it. Every setting
// group is listed; one that is missing would be shown under "general".
const setupTabs = [
  { id: "archiveorg", label: "Archive.org", groups: ["Archive.org"] },
  { id: "telegram", label: "Telegram", groups: ["Telegram"] },
  { id: "recording", label: "Recording and server load", groups: ["Recording", "Performance", "Stream finder", "Track statistics"], all: true },
  { id: "storage", label: "Storage and limits", groups: ["Storage", "Data and storage caps"], all: true },
  { id: "copies", label: "Backups and copies", groups: ["Backups and offload", "Storage destinations"] },
  { id: "guides", label: "Programme guides", groups: ["Programme guide"] },
  { id: "speech", label: "Speech and AI", groups: ["Transcription", "AI"] },
  { id: "servers", label: "Observed servers", groups: ["Observed servers"], all: true },
  { id: "general", label: "General and security", groups: ["General", "Security", "Network", "Cloud", "Hybrid frontend"] },
  { id: "manage", label: "Delete, move and log", groups: [] },
  { id: "config", label: "Export and import", groups: [] },
  { id: "account", label: "Login", groups: [], all: true },
];

let currentPage = "stations";
let currentTab = "";

function visibleTabs() { return setupTabs.filter((tab) => tab.all || isAdmin()); }

function tabOfGroup(group) { return (setupTabs.find((tab) => tab.groups.includes(group)) || setupTabs.find((tab) => tab.id === "general")).id; }

// showPage shows a page, or a group of the settings page. The key of a setting
// in place of the group shows that setting; before the settings are there it
// is kept in wantedSetting.
let wantedSetting = "";
function showPage(name, tab) {
  if (!pageNames.includes(name)) name = "stations";
  const key = name === "setup" && isAdmin() && /^OASA_[A-Z0-9_]+$/.test(tab || "") ? tab : "";
  const item = settingItems.get(key);
  wantedSetting = settingItems.size ? "" : key;
  const changed = name !== currentPage;
  const from = finding() ? "" : currentTab;
  stopFinding();
  currentPage = name;
  for (const page of document.querySelectorAll(".page")) page.hidden = page.dataset.page !== name;
  for (const link of $("menu").children) {
    if (link.dataset.page === name) link.setAttribute("aria-current", "page"); else link.removeAttribute("aria-current");
  }
  if (name === "setup") showTab(item ? tabOfGroup(item.group) : key ? currentTab : tab || currentTab);
  else for (const details of setupDetails()) details.open = false;
  const address = "#" + (name === "setup" ? `setup-${item || wantedSetting ? key : currentTab}` : name);
  if (location.hash !== address) history.pushState(null, "", location.pathname + location.search + address);
  if (changed) window.scrollTo(0, 0); else if (name === "setup" && currentTab !== from) startOfGroup();
  if (item) showSetting(key);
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
  const search = finding();
  for (const el of tabButtons()) {
    el.setAttribute("aria-current", String(!search && el.dataset.tab === currentTab));
    el.tabIndex = el.dataset.tab === currentTab ? 0 : -1;
  }
  $("setup-select").value = search ? "" : currentTab;
  for (const panel of document.querySelectorAll("#setup-panels > .panel")) {
    const settings = panel.id === "settings-section";
    panel.hidden = settings ? !isAdmin() || (!search && tab.groups.length === 0) : search || panel.dataset.tabs !== currentTab;
  }
  drawSettingRows();
  keepClearOfBar();
  // Opening a part loads it, and only open parts are refreshed.
  for (const details of setupDetails()) details.open = Boolean(details.closest(".panel") && !details.closest(".panel").hidden && !details.hidden);
  drawParts();
  showTabButton();
}

function tabButtons() { return Array.from($("setup-tabs").querySelectorAll("button")); }

function drawSetupTabs() {
  $("setup-tabs").replaceChildren(...visibleTabs().map((tab) => {
    const el = button(t(tab.label), () => showPage("setup", tab.id));
    el.dataset.tab = tab.id;
    return el;
  }));
  // A search shows no group; the phone's list then says "Search".
  const search = new Option(t("Search"), "");
  search.hidden = true;
  $("setup-select").replaceChildren(search, ...visibleTabs().map((tab) => new Option(t(tab.label), tab.id)));
}
$("setup-select").addEventListener("change", () => { notice(""); showPage("setup", $("setup-select").value); });

// The list of the groups is one stop of the Tab key; the arrow keys move in it.
$("setup-tabs").addEventListener("keydown", (event) => {
  const tabs = tabButtons();
  const at = tabs.indexOf(event.target);
  if (at < 0 || event.ctrlKey || event.altKey || event.metaKey || event.shiftKey) return;
  const next = { ArrowDown: at + 1, ArrowUp: at - 1, Home: 0, End: tabs.length - 1 }[event.key];
  if (next === undefined) return;
  event.preventDefault();
  const el = tabs[(next + tabs.length) % tabs.length];
  for (const other of tabs) other.tabIndex = other === el ? 0 : -1;
  el.focus();
});
$("setup-tabs").addEventListener("focusout", (event) => {
  if (!$("setup-tabs").contains(event.relatedTarget)) for (const el of tabButtons()) el.tabIndex = el.dataset.tab === currentTab ? 0 : -1;
});

// showTabButton keeps the current group in view when the window is too low for
// the whole list.
function showTabButton() {
  const nav = $("setup-nav");
  const el = nav.querySelector("[aria-current=true]");
  if (!el || nav.scrollHeight <= nav.clientHeight) return;
  const box = el.getBoundingClientRect(), frame = nav.getBoundingClientRect();
  if (box.top < frame.top || box.bottom > frame.bottom) nav.scrollTop += box.top - frame.top - (frame.height - box.height) / 2;
}

// startOfGroup goes to the first line of the group that was opened, unless it
// is on the screen already.
function startOfGroup() {
  const start = $("setup-select").getClientRects().length ? $("setup-tabs") : $("setup-panels");
  if (start.getBoundingClientRect().top < parseFloat(getComputedStyle(document.documentElement).scrollPaddingTop)) start.scrollIntoView();
}

// drawParts lists the parts of the open group, its setting groups and status
// panels, as links to them.
function drawParts() {
  const old = $("setup-parts");
  const seen = (el) => el && el.getClientRects().length > 0;
  const parts = finding() ? [] : [
    ...Array.from($("settings-groups").children, (group) => [t(group.dataset.group), () => groupBox(group.dataset.group).querySelector("legend")]),
    ...Array.from(document.querySelectorAll("#setup-panels > .panel:not(#settings-section)"), (panel) => {
      const head = Array.from(panel.querySelectorAll("summary, h2, h3")).find(seen);
      return [panel.dataset.part ? t(panel.dataset.part) : head?.textContent, () => head];
    }),
  ].filter(([, target]) => seen(target()));
  if (parts.length < 2) { old?.remove(); return; }
  const names = JSON.stringify(parts.map(([name]) => name));
  const current = tabButtons().find((el) => el.dataset.tab === currentTab);
  if (old?.dataset.names === names && old.previousElementSibling === current) return;
  old?.remove();
  const list = document.createElement("div");
  list.id = "setup-parts";
  list.className = "parts";
  list.dataset.names = names;
  list.setAttribute("role", "group");
  list.setAttribute("aria-label", current.textContent);
  for (const [name, target] of parts) {
    const link = document.createElement("a");
    link.href = `#setup-${currentTab}`;
    link.textContent = name;
    link.addEventListener("click", (event) => {
      if (event.ctrlKey || event.metaKey || event.shiftKey) return;
      event.preventDefault();
      const el = target();
      if (!el.matches("summary")) el.tabIndex = -1;
      el.scrollIntoView();
      el.focus({ preventScroll: true });
    });
    list.appendChild(link);
  }
  current.after(list);
}

function groupBox(group) { return Array.from($("settings-groups").children).find((el) => el.dataset.group === group); }

// ---- Search in the settings ----

// settingFilter is "", "web" (saved here), "environment" or "changed" (not
// saved); together with the words of the search field it chooses settings of
// all groups.
let settingFilter = "";
let scrollBeforeFinding = 0;

function finding() { return Boolean(settingFilter || $("settings-search").value.trim()); }

// plain drops case and accents, so that "allomas" finds "Állomás".
function plain(text) { return text.normalize("NFD").replace(/\p{M}/gu, "").toLowerCase().replaceAll("ł", "l").replaceAll("ß", "ss"); }

let settingTexts = new Map(); // key to what the search looks at
function settingTextOf(item) {
  if (!settingTexts.has(item.key)) {
    const tab = setupTabs.find((other) => other.id === tabOfGroup(item.group));
    settingTexts.set(item.key, plain([t(item.label), item.key, item.key.replaceAll("_", " "), t(item.help || ""), t(item.group), t(tab.label)].join("\n")));
  }
  return settingTexts.get(item.key);
}

function foundSetting(row, words) {
  const item = settingItems.get(row.dataset.setting);
  if (settingFilter === "changed" ? !row.classList.contains("changed") : settingFilter && item.source !== settingFilter) return false;
  return words.every((word) => settingTextOf(item).includes(word));
}

// stopFinding empties the search; the caller shows a group.
function stopFinding() {
  settingFilter = "";
  $("settings-search").value = "";
}

// find shows the settings that match, or the group again when nothing is
// looked for any more.
function find(before) {
  const now = finding();
  if (now && !before) scrollBeforeFinding = scrollY;
  showTab(currentTab);
  if (now) startOfGroup(); else if (before) window.scrollTo(0, scrollBeforeFinding);
}

let foundBefore = false;
$("settings-search").addEventListener("input", () => { find(foundBefore); });
$("settings-search").addEventListener("keydown", (event) => {
  if (event.key === "Escape" && finding()) {
    event.preventDefault();
    stopFinding();
    find(true);
  } else if (event.key === "Enter") {
    const row = Array.from($("settings-groups").querySelectorAll(".setting")).find((el) => el.getClientRects().length > 0);
    if (row && finding()) showSetting(row.dataset.setting);
  }
});

function chooseFilter(name) {
  const before = finding();
  settingFilter = settingFilter === name ? "" : name;
  find(before);
}

// drawFilters draws the buttons beside the search with their numbers.
function drawFilters() {
  const box = $("settings-filters");
  if (!box.children.length) {
    for (const [name, label] of [["web", t("saved here")], ["environment", t("from environment")], ["changed", t("not saved")]]) {
      const el = button("", () => chooseFilter(name));
      el.dataset.filter = name;
      el.dataset.label = label;
      box.appendChild(el);
    }
  }
  const items = Array.from(settingItems.values());
  const changed = $("settings-groups").querySelectorAll(".setting.changed").length;
  for (const el of box.children) {
    const name = el.dataset.filter;
    const n = name === "changed" ? changed : items.filter((item) => item.source === name).length;
    const text = `${el.dataset.label} ${n}`;
    if (el.textContent !== text) el.textContent = text;
    el.setAttribute("aria-pressed", String(settingFilter === name));
    el.hidden = !n && settingFilter !== name;
  }
}

// drawSettingRows shows the settings of the open group, or those that were
// found. The settings for tuning stay folded, but never a changed or refused
// one or the one in use.
function drawSettingRows() {
  const search = finding();
  foundBefore = search;
  const words = plain($("settings-search").value).split(/\s+/).filter(Boolean);
  let found = 0;
  $("settings-groups").classList.toggle("finding", search);
  for (const group of $("settings-groups").children) {
    const open = moreOpen.has(group.dataset.group);
    let shown = 0;
    for (const row of group.querySelectorAll(".setting")) {
      const inUse = row.contains(document.activeElement);
      const match = search && foundSetting(row, words);
      if (match) found++;
      row.hidden = search ? !match && !inUse
        : Boolean(row.dataset.more) && !open && !inUse && !row.classList.contains("changed") && !row.querySelector(".setting-error");
      if (!row.hidden) shown++;
    }
    group.hidden = search ? !shown : tabOfGroup(group.dataset.group) !== currentTab;
    const place = group.querySelector(".place");
    if (place) place.hidden = !search;
    const more = group.querySelector(".more");
    if (more) { more.hidden = search; more.setAttribute("aria-expanded", String(open)); }
  }
  const text = !search || !settingItems.size ? "" : found ? t("{n} of {total} settings", { n: found, total: settingItems.size }) : t("No results.");
  if ($("settings-found").textContent !== text) $("settings-found").textContent = text;
  drawFilters();
}

// The link of a setting that was found leads to its place, also when the
// address names it already.
$("settings-groups").addEventListener("click", (event) => {
  const link = event.target.closest(".setting-key");
  if (!link || link.hash !== location.hash || event.ctrlKey || event.metaKey || event.shiftKey) return;
  event.preventDefault();
  showPage("setup", link.hash.slice("#setup-".length));
});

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

// settingRows are the rows of the settings that can be edited here.
function settingRows() { return Array.from($("settings-groups").querySelectorAll(".setting[data-editable]")); }

function settingFieldOf(row) { return row.querySelector("[data-key]"); }

// settingChange is what saving would do with a row, or null: store a value,
// or with reset remove the saved one.
function settingChange(row) {
  const field = settingFieldOf(row);
  const key = row.dataset.setting;
  if (row.dataset.reset) return { row, key, reset: true };
  if (row.querySelector("[data-clear]")?.checked) return { row, key, value: "" };
  const value = fieldValue(field);
  return value === field.dataset.initial ? null : { row, key, value };
}

function settingChanges() { return settingRows().map(settingChange).filter(Boolean); }

// rowState is what is typed into a row, exactly as it looks; restoreRow puts
// it into the row that was drawn in its place.
function rowState(row) {
  const field = settingFieldOf(row);
  return { key: row.dataset.setting, edited: Boolean(settingChange(row)), value: fieldValue(field), text: field.value,
    clear: Boolean(row.querySelector("[data-clear]")?.checked), reset: Boolean(row.dataset.reset), error: row.querySelector(".setting-error")?.textContent };
}

function sameState(a, b) { return Boolean(b) && ["value", "clear", "reset"].every((name) => a[name] === b[name]); }

function rowOfSetting(key) { return $("settings-groups").querySelector(`[data-setting="${key}"]`); }

function restoreRow(state) {
  const row = rowOfSetting(state.key);
  if (!row || !row.dataset.editable) return;
  const field = settingFieldOf(row);
  setFieldValue(field, state.value);
  if (field.matches("textarea")) field.value = state.text;
  const clear = row.querySelector("[data-clear]");
  if (clear) clear.checked = state.clear;
  if (state.reset && settingItems.get(state.key).source === "web") row.dataset.reset = "1";
  if (state.error) markSetting(row, state.error);
}

function undoRow(row) {
  const field = settingFieldOf(row);
  setFieldValue(field, field.dataset.initial);
  const clear = row.querySelector("[data-clear]");
  if (clear) clear.checked = false;
  delete row.dataset.reset;
  markSetting(row, "");
}

// useFallback fills in the value a setting has without a saved one. It is a
// change like any other: Save sends it, Undo takes it back.
function useFallback(row) {
  const keyboard = document.activeElement.matches(":focus-visible");
  const item = settingItems.get(row.dataset.setting);
  undoRow(row);
  setFieldValue(settingFieldOf(row), item.fallback || "");
  if (item.source === "web") row.dataset.reset = "1";
  drawSettingChanges();
  // The button is gone now. On a phone the focus must not open the keyboard.
  if (keyboard) focusSetting(item.key);
  else { row.tabIndex = -1; row.focus({ preventScroll: true }); }
}

// focusSetting puts the focus into the field of a setting, or on its row when
// the field cannot be used.
function focusSetting(key) {
  const field = $(`setting-${key}`);
  if (!field) return;
  field.closest(".setting").hidden = false;
  const target = field.querySelector("input:not(:disabled)") || (field.disabled ? field.closest(".setting") : field);
  if (target.matches(".setting")) target.tabIndex = -1;
  target.focus({ preventScroll: true });
}

// markSetting shows at a setting why its value was refused, until the value is
// edited; an empty text takes the mark away.
function markSetting(row, text) {
  const field = row.querySelector(`#setting-${row.dataset.setting}`);
  const id = `setting-${row.dataset.setting}-error`;
  row.querySelector(".setting-error")?.remove();
  const described = (field.getAttribute("aria-describedby") || "").split(" ").filter((other) => other && other !== id);
  field.removeAttribute("aria-invalid");
  if (text) {
    field.setAttribute("aria-invalid", "true");
    const error = document.createElement("p");
    error.id = id;
    error.className = "setting-error";
    error.textContent = text;
    row.querySelector(".setting-control").appendChild(error);
    described.unshift(id);
  }
  if (described.length) field.setAttribute("aria-describedby", described.join(" ")); else field.removeAttribute("aria-describedby");
}

// settingErrorText names the setting as the page does when the message begins
// with its key.
function settingErrorText(item, detail) {
  if (!detail.startsWith(item.key)) return t(detail);
  const named = t(item.label) + detail.slice(item.key.length);
  const text = t(named);
  return text !== named || t(detail) === detail ? text : t(detail);
}

// showSettingErrors marks the refused settings and goes to the first one.
function showSettingErrors(list) {
  const known = list.map(({ setting, detail }) => ({ row: rowOfSetting(setting), item: settingItems.get(setting), detail })).filter((error) => error.row);
  if (!known.length) { notice(t(list[0].detail)); return; }
  for (const { row, item, detail } of known) markSetting(row, settingErrorText(item, detail));
  drawSettingChanges();
  revealSetting(known[0].item.key);
}

// revealSetting opens the group of a setting and puts the focus into it. One
// that a search shows is there already.
function revealSetting(key) {
  if (currentPage !== "setup" || !finding() || rowOfSetting(key).getClientRects().length === 0) showPage("setup", tabOfGroup(settingItems.get(key).group));
  showSetting(key);
}

// showSetting scrolls to a setting of the open group and puts the focus into it.
function showSetting(key) {
  const row = rowOfSetting(key);
  if (row.dataset.more && !finding()) moreOpen.add(row.closest("fieldset").dataset.group);
  drawSettingRows();
  row.scrollIntoView({ block: "center" });
  focusSetting(key);
}

// moreOpen are the groups whose "More options" are shown; the browser
// remembers them.
let moreOpen = new Set();
try { moreOpen = new Set(JSON.parse(localStorage.getItem("oasa-settings-more"))); } catch { /* storage unavailable */ }

function toggleMore(group) {
  if (!moreOpen.delete(group)) moreOpen.add(group);
  try { localStorage.setItem("oasa-settings-more", JSON.stringify([...moreOpen])); } catch { /* storage unavailable */ }
  drawSettingRows();
}

// openCaps goes to the form that edits a cap.
function openCaps(key) {
  showPage("setup", "storage");
  $("usage-edit").open = true;
  const field = capsField(key);
  field.scrollIntoView({ block: "center" });
  field.focus({ preventScroll: true });
}

// keepClearOfBar tells the browser how much of the page the save bar covers,
// so that a field that gets the focus is scrolled above it.
function keepClearOfBar() {
  const bar = $("settings-save");
  const height = bar.offsetHeight && bar.offsetHeight + parseFloat(getComputedStyle(bar).bottom) + 12;
  document.documentElement.style.scrollPaddingBottom = height ? `${height}px` : "";
}
window.addEventListener("resize", keepClearOfBar);
// On a phone the player lies over the lower edge of the page and is as high as
// its text needs, so the save bar is placed above the height it has now.
new ResizeObserver(() => {
  document.documentElement.style.setProperty("--player-height", `${$("player").offsetHeight}px`);
  keepClearOfBar();
}).observe($("player"));

// drawSettingChanges draws what depends on the unsaved changes: the marks of
// the rows, groups and the menu, and the save bar. The bar shows one state at
// a time: applying, changes to save, or saved changes that wait for Apply.
let lastChanged = [];
function drawSettingChanges() {
  const bar = $("settings-save");
  const inBar = bar.contains(document.activeElement);
  const changes = settingChanges();
  const n = changes.length;
  const changed = new Set(changes.map((change) => change.row));
  for (const row of settingRows()) {
    const item = settingItems.get(row.dataset.setting);
    const field = settingFieldOf(row);
    row.classList.toggle("changed", changed.has(row));
    drawSettingBadges(row);
    row.querySelector(".use-fallback").hidden = Boolean(row.dataset.reset) || (item.source !== "web" && (item.kind === "secret" || !changed.has(row)));
    const show = row.querySelector(".show");
    if (show && !field.value) { field.type = "password"; show.setAttribute("aria-pressed", "false"); }
    if (show) show.hidden = !field.value;
  }
  // The list of what is not saved ends with the last change.
  if (settingFilter === "changed" && !n && !$("settings-groups").contains(document.activeElement)) { settingFilter = ""; find(true); } else drawSettingRows();
  const count = (number) => t(number === 1 ? "1 change is not saved yet." : "{n} changes are not saved yet.", { n: number });
  const places = changes.map((change) => tabOfGroup(settingItems.get(change.key).group));
  for (const option of $("setup-select").options) {
    const text = t(setupTabs.find((tab) => tab.id === option.value)?.label || "Search") + (places.includes(option.value) ? " •" : "");
    if (option.textContent !== text) option.textContent = text;
  }
  for (const el of [...tabButtons(), ...$("menu").children]) {
    const here = el.dataset.tab ? places.filter((tab) => tab === el.dataset.tab).length : el.dataset.page === "setup" ? n : 0;
    el.classList.toggle("changed", here > 0);
    if (here) el.setAttribute("aria-description", count(here)); else el.removeAttribute("aria-description");
  }
  if (n) lastChanged = changes.map((change) => change.key);
  else { passwordWanted = false; $("settings-password").value = ""; }
  const waiting = !n && !settingsApplying && Boolean(settingsData?.restart_pending);
  const status = settingsApplying ? t("Applying the settings…") : n ? count(n) : t("Everything is saved.");
  if ($("settings-changes").textContent !== status) $("settings-changes").textContent = status;
  $("settings-changes").hidden = waiting;
  $("settings-pending").hidden = !waiting;
  $("settings-password-field").hidden = settingsApplying || (!passwordWanted && !changes.some((change) => change.row.dataset.sensitive));
  $("settings-undo").hidden = $("settings-submit").hidden = settingsApplying || !n;
  // A disabled button would drop the focus, so a running save only says it.
  $("settings-submit").setAttribute("aria-disabled", String(settingsSaving));
  $("settings-submit").disabled = settingsApplying;
  $("settings-apply").hidden = !waiting && !settingsApplying;
  $("settings-apply").disabled = settingsApplying || !settingsData?.can_apply;
  bar.classList.toggle("dirty", n > 0 && !settingsApplying);
  bar.hidden = !n && !waiting && !settingsApplying;
  keepClearOfBar();
  const usable = (el) => el.getClientRects().length > 0 && !el.disabled;
  // Some browsers move the focus to the document as soon as it is hidden.
  if (!inBar || (bar.contains(document.activeElement) && usable(document.activeElement))) return;
  // The control that was used is gone: go on where the work goes on.
  const next = [$("settings-apply"), settingsApplying && $("settings-changes"), ...lastChanged.map((key) => $(`setting-${key}`)),
    finding() && $("settings-search"), $("setup-tabs").querySelector("[aria-current=true]"), $("setup-select"), $("main")].find((el) => el && usable(el));
  if (next.dataset.key) focusSetting(next.dataset.key); else next.focus({ preventScroll: true });
}

// askSettingsPassword shows the password field after the server asked for the
// password or refused it; Enter in it repeats the save.
let passwordWanted = false;
function askSettingsPassword() {
  passwordWanted = true;
  drawSettingChanges();
  $("settings-password").value = "";
  $("settings-password").focus();
}

$("settings-groups").addEventListener("input", (event) => {
  const row = event.target.closest(".setting");
  if (row?.dataset.editable) {
    const clear = row.querySelector("[data-clear]");
    delete row.dataset.reset;
    markSetting(row, "");
    const field = settingFieldOf(row);
    if (event.target === clear) { if (clear.checked) field.value = ""; } else {
      if (clear) clear.checked = false;
      if (field.type === "checkbox") setFieldValue(field, fieldValue(field));
    }
  }
  drawSettingChanges();
});
// On a phone the help is folded to two lines. Using the field of a setting
// unfolds it for good: folding it again would move the next field away from
// under the finger. A tap on the text does both.
$("settings-groups").addEventListener("focusin", (event) => event.target.closest(".setting")?.classList.add("open"));
$("settings-groups").addEventListener("click", (event) => { if (event.target.matches(".setting > small")) event.target.parentElement.classList.toggle("open"); });
// Browsers scroll only the caret of a tall field into view.
$("settings-groups").addEventListener("focusin", (event) => { if (event.target.matches("textarea")) event.target.scrollIntoView({ block: "nearest" }); });
// A value is checked when its field is left. When a press of the mouse leaves
// it, the mark waits for the release: it moves the rows below, and the control
// under the mouse would not get its click.
let pointerDown = false;
let leftRow = null;
window.addEventListener("pointerdown", () => { pointerDown = true; }, true);
for (const name of ["pointerup", "pointercancel"]) window.addEventListener(name, () => {
  pointerDown = false;
  if (leftRow) setTimeout(checkRow, 0, leftRow);
  leftRow = null;
}, true);
$("settings-groups").addEventListener("change", (event) => {
  const row = event.target.closest(".setting");
  if (pointerDown) leftRow = row; else checkRow(row);
});

function checkRow(row) {
  // Emptying the page sends a last "change" from a field that had the focus,
  // after the settings have been forgotten.
  const change = row.dataset.editable && row.isConnected && settingItems.has(row.dataset.setting) && settingChange(row);
  const problem = change && !change.reset && settingProblem(settingItems.get(change.key), change.value);
  if (problem) markSetting(row, settingErrorText(settingItems.get(change.key), problem));
}
$("settings-undo").addEventListener("click", () => {
  for (const change of settingChanges()) undoRow(change.row);
  drawSettingChanges();
});
// unsavedInput tells whether a reload would lose something: a changed setting,
// or input in one of the forms that are saved on their own.
function unsavedInput() { return settingChanges().length > 0 || Boolean(document.querySelector("form[data-unsaved]")); }
window.addEventListener("beforeunload", (event) => { if (authenticated && unsavedInput()) event.preventDefault(); });

// ---- Day of the Listen page ----

function moveDay(days) {
  const day = Date.parse($("day").value + "T00:00:00Z");
  $("day").value = new Date((Number.isFinite(day) ? day : Date.now()) + days * 86400000).toISOString().slice(0, 10);
  loadTimeline().catch((err) => notice(err.message));
}
$("day-back").addEventListener("click", () => moveDay(-1));
$("day-next").addEventListener("click", () => moveDay(1));
$("day").addEventListener("change", () => { if ($("day").value) loadTimeline().catch((err) => notice(err.message)); });
