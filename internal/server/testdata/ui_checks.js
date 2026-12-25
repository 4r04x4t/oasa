"use strict";
// Browser checks of single parts of the web interface. ui_checks_test.go
// prepares the server and runs one of them:
//   node ui_checks.js URL PASSWORD CHECK
const { execSync, execFileSync } = require("node:child_process");
const { createRequire } = require("node:module");
let playwright;
try {
  const requireGlobal = createRequire(execSync("npm root -g", { stdio: ["ignore", "pipe", "ignore"] }).toString().trim() + "/index.js");
  try { playwright = requireGlobal("playwright"); } catch { playwright = requireGlobal("playwright-core"); }
} catch {
  const dependencies = JSON.parse(execFileSync("pnpm", ["list", "-g", "--json", "--depth", "0"]).toString())[0].dependencies;
  playwright = require((dependencies.playwright || dependencies["playwright-core"]).path);
}

const [, , url, password, chosen] = process.argv;
let failed = false;

// check reports a difference and goes on.
function check(name, got, want) {
  if (JSON.stringify(got) === JSON.stringify(want)) return;
  failed = true;
  console.log(`FAIL ${name}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
}

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// An error of the page fails a check, also one that looks fine otherwise. A
// check that takes a script away on purpose names the error that this causes.
const expectedErrors = new Set();
const failOnPageErrors = (page) => page.on("pageerror", (error) => {
  if (expectedErrors.has(error.message)) return;
  failed = true;
  console.log(`FAIL error in the page: ${error.message}`);
});

// A configured language model; summaries and translations are answered by
// the check itself.
const llmStatus = { targets: ["en", "hu"], queue: {}, providers: [{ name: "local", model: "test", configured: true, listed: true }] };

// view shows a page of the interface (or a group of the settings page) and
// unfolds the given parts of it.
const view = (page, name, tab, ...folds) => page.evaluate(([n, t, ids]) => { showPage(n, t || undefined); for (const id of ids) $(id).open = true; }, [name, tab, folds]);

// fromMenu presses a button of a row's "…" menu.
async function fromMenu(row, name) {
  await row.locator("details.menu > summary").click();
  await row.locator("details.menu").getByRole("button", { name, exact: true }).click();
}

// openSettings shows a group of the settings page with its settings drawn;
// settingOf finds the row of a setting.
async function openSettings(page, tab) {
  await page.waitForFunction(() => $("settings-groups").children.length > 0);
  const loaded = page.waitForResponse("**/api/settings");
  await view(page, "setup", tab);
  await loaded;
  await sleep(300);
}
// unfold shows the "More options" of a setting group.
const unfold = (page, group) => page.locator(`.settings-group[data-group="${group}"] .more`).click();
const settingOf = (page) => (key) => page.locator(".setting", { has: page.locator(`#setting-${key}`) });

// loadDay shows a UTC day of the station chosen on the Listen page.
async function loadDay(page, day) {
  await view(page, "listen");
  await page.locator("#day").fill(day);
  const loaded = page.waitForResponse("**/api/timeshift/timeline?*");
  await page.locator("#load-timeline").click();
  await loaded;
}

const transcript = (page) => page.locator("#transcript-pane-lines li > span").allTextContents();

// The checks run in a page that is logged in, with English texts.
// poll lets the page's 10-second refresh run once, to its end; get reads an
// API path.
const checks = {
  async loginDetails({ page, get }) {
    const submit = async (current) => {
      await view(page, "setup", "account");
      await page.locator("#current-password").fill(current);
      await page.locator("#new-identifier").fill("NEW-IDENTITY-001");
      await page.locator("#new-password").fill("new-password-123");
      const answered = page.waitForResponse("**/api/auth/credentials");
      await page.locator("#credentials-form button").click();
      const status = (await answered).status();
      await sleep(500);
      return page.evaluate((code) => ({ status: code, app: !document.getElementById("app").hidden, login: !document.getElementById("login-section").hidden,
        notice: document.getElementById("notice").textContent,
        fields: document.getElementById("current-password").value + document.getElementById("new-password").value }), status);
    };
    const typo = await submit("not-the-password");
    check("notice after a mistyped current password", typo.notice, "Wrong current password");
    check("session after a mistyped current password", (await get("/api/auth/me")).user.identifier, "TEST-IDENTITY-01");
    check("[app shown, login shown] after a mistyped current password", [typo.app, typo.login], [true, false]);
    if (!typo.app) { await page.reload(); await page.locator("#app").waitFor({ state: "visible" }); }
    const changed = await submit(password);
    check("status of the change", changed.status, 200);
    check("notice after the change", changed.notice, "Login details changed; log in again.");
    check("[app shown, login shown] after the change", [changed.app, changed.login], [false, true]);
    check("passwords left in the form", changed.fields, "");
  },

  async dailyRuleWithoutTargets({ page, get }) {
    await view(page, "uploads", "", "daily-settings");
    for (const [id, box, name] of [["1", "#daily-upload", "Archive.org upload"], ["2", "#daily-dest-s3", "S3 copy"]]) {
      await page.locator("#daily-station").selectOption(id);
      await page.locator("#daily-enabled").uncheck();
      if (await page.locator("#daily-rights").isVisible()) await page.locator("#daily-rights").check();
      // What a user can do: untick the target when the page allows it.
      if (await page.locator(box).isEnabled()) await page.locator(box).uncheck();
      check(`${name}: an accidental untick can be undone`, await page.locator(box).isEnabled(), true);
      const answered = page.waitForResponse("**/api/daily-archive/rules");
      await page.locator("#daily-form").evaluate((form) => form.requestSubmit());
      await answered;
      await sleep(500);
      const rule = (await get("/api/daily-archive")).rules.find((r) => r.station_id === Number(id));
      check(`${name}: rule enabled after switching it off (notice: ${await page.locator("#notice").textContent()})`, rule.enabled, false);
      check(`${name}: the target cannot be ticked once it is off`, await page.locator(box).isEnabled(), false);
    }
  },

  async dailyWithdraw({ page, get }) {
    await view(page, "uploads", "", "daily-settings");
    const asked = [];
    page.on("dialog", (dialog) => asked.push(dialog.message()));
    const save = async (id) => {
      asked.length = 0;
      await page.locator("#daily-station").selectOption(id);
      await page.locator("#daily-upload").uncheck();
      const answered = page.waitForResponse("**/api/daily-archive/rules");
      await page.locator("#daily-form").evaluate((form) => form.requestSubmit());
      await answered;
      await sleep(500);
      check(`upload of station ${id} after saving`, (await get("/api/daily-archive")).rules.find((r) => r.station_id === Number(id)).upload, false);
      return asked.map((text) => text.slice(0, 53));
    };
    check("question while a day waits for its upload", await save("1"), ["Days of this station still wait to be uploaded to Arc"]);
    check("question while no day waits", await save("2"), []);
  },

  async tableRedraw({ page, poll, get }) {
    const focused = () => page.evaluate(() => [document.activeElement.textContent, document.activeElement.closest("tr")?.querySelector(".station-name").textContent]);
    const row = (name) => page.locator("#station-rows tr", { hasText: name });
    const toggle = row("Alpha").locator(".toggle");
    check("button before", [await toggle.textContent(), await toggle.getAttribute("aria-label")], ["Record", "Record Alpha"]);
    check("group before", await page.locator("#station-rows tr.group th").first().evaluate((head) => head.firstChild.textContent), "Not saving audio");
    await toggle.click();
    await sleep(1000);
    await poll();
    check("station records on the server", (await get("/api/stations")).stations.find((s) => s.name === "Alpha").is_running, true);
    check("button after starting and one poll", [await toggle.textContent(), await toggle.getAttribute("aria-label")], ["Stop", "Stop recording Alpha"]);
    check("focus after starting and one poll", await focused(), ["Stop", "Alpha"]);
    check("groups of the list", await page.locator("#station-rows tr").evaluateAll((rows) => rows.map((r) => (r.querySelector(".station-name") || r.querySelector("th").firstChild).textContent)),
      ["Recording audio", "Alpha", "Beta"]); // the test's recorder has one state for all

    // An open menu stays open, and the focus stays in its row when another
    // row appears above it.
    await row("Beta").locator("details.menu > summary").click();
    await page.evaluate(() => request("/api/stations", "POST", { name: "Aardvark", slug: "aardvark", description: "",
      stream_url: "https://invalid.example/c", mode: "bypass", transcode_codec: "mp3", bitrate: "128k", segment_minutes: 5, retention_days: 30 }));
    await poll();
    check("the open menu after one poll", await row("Beta").locator("details.menu").getAttribute("open"), "");
    await page.keyboard.press("Escape");
    await row("Beta").locator(".toggle").focus();
    await poll();
    check("a station added meanwhile", await row("Aardvark").count(), 1);
    check("focus after another station was added", await focused(), ["Stop", "Beta"]);

    await view(page, "setup", "recording");
    const setting = page.locator(".setting", { has: page.locator("#setting-OASA_MAX_RECORDERS") });
    check("setting before", [await setting.locator("input").inputValue(), await setting.locator(".source").textContent()], ["7", "saved here"]);
    const onServer = async () => (await get("/api/settings")).settings.find((item) => item.key === "OASA_MAX_RECORDERS");
    await setting.getByRole("button", { name: "Use default" }).click();
    await sleep(1000);
    check("setting on the server before saving", (await onServer()).source, "web");
    await page.locator("#settings-submit").click();
    await page.waitForFunction(() => !settingsSaving);
    const stored = await onServer();
    check("setting on the server", stored.source, "default");
    check("setting after Use default", [await setting.locator("input").inputValue(), await setting.locator(".source").textContent()], [stored.value, "default"]);
  },

  async unsavedInput({ page, poll }) {
    await page.evaluate(() => { for (const details of document.querySelectorAll("details")) details.open = true; });
    await poll();
    const forms = [["daily archive", "#daily-enabled", "uploads"], ["storage caps", "#usage-storage-cap", "setup", "storage"],
      ["automatic transcription", "#auto-titles", "listen"], ["automatic summaries", "#llm-auto-summarize", "listen"]];
    for (const [name, selector, where, tab] of forms) {
      await view(page, where, tab);
      const input = page.locator(selector);
      const box = (await input.getAttribute("type")) === "checkbox";
      const value = () => (box ? input.isChecked() : input.inputValue());
      if (box) await input.check(); else await input.fill("50GiB");
      await page.evaluate(() => document.activeElement.blur());
      await poll();
      check(`${name}: unsaved input after one poll`, await value(), box ? true : "50GiB");
    }
    // Choosing another station shows that station's stored settings.
    await view(page, "uploads");
    await page.locator("#daily-station").selectOption("2");
    check("daily archive: input after choosing another station", await page.locator("#daily-enabled").isChecked(), false);
    // Unsaved input must not move to another station when its own is gone.
    await page.locator("#daily-enabled").check();
    await page.evaluate(() => document.activeElement.blur());
    await page.route("**/api/stations", async (route) => {
      const response = await route.fetch();
      const data = await response.json();
      return route.fulfill({ response, json: { ...data, stations: data.stations.filter((station) => station.id !== 2) } });
    });
    await poll();
    check("daily archive: [station, enabled] after the chosen station was deleted",
      [await page.locator("#daily-station").inputValue(), await page.locator("#daily-enabled").isChecked()], ["1", false]);
  },

  async capsSavedAgain({ page, get }) {
    await view(page, "setup", "storage", "usage-edit");
    const stored = async (key) => (await get("/api/usage")).settings[key];
    // Enter in a field saves the form and leaves the focus in it.
    const save = async (field) => {
      const answered = page.waitForResponse("**/api/usage/caps");
      const loaded = page.waitForResponse("**/api/usage");
      await page.locator(field).press("Enter");
      await answered;
      await loaded;
      await sleep(300);
    };
    for (const size of ["80GiB", "50GiB"]) {
      await page.locator("#usage-storage-cap").fill(size);
      await save("#usage-storage-cap");
      check(`storage cap on the server after saving ${size}`, await stored("OASA_STORAGE_CAP"), size);
    }
    for (const action of ["stop", "warn"]) {
      await page.locator("#usage-enforce").selectOption(action);
      await save("#usage-password");
      check(`action on the server after saving ${action}`, await stored("OASA_DATA_CAP_ENFORCE"), action);
    }
  },

  async typingDuringASave({ page, get }) {
    const opened = page.waitForResponse("**/api/settings");
    await view(page, "setup", "recording");
    await opened;
    await sleep(300);
    // The two settings are in different groups; typed input stays when the
    // group changes.
    const field = (id, tab) => ({ fill: async (text) => { await view(page, "setup", tab); await page.locator(id).fill(text); }, inputValue: () => page.locator(id).inputValue() });
    const recorders = field("#setting-OASA_MAX_RECORDERS", "recording");
    const address = field("#setting-OASA_PUBLIC_URL", "general");
    check("state before typing", await page.locator("#settings-changes").textContent(), "Everything is saved.");
    let typed;
    await page.route("**/api/settings", async (route) => {
      if (route.request().method() === "POST") await typed;
      return route.continue();
    });
    // save presses the button, runs typing while the answer is on its way and
    // waits until the settings are drawn again.
    const save = async (typing) => {
      const drawn = page.waitForResponse((response) => response.url().endsWith("/api/settings") && response.request().method() === "GET");
      let done;
      typed = new Promise((resolve) => { done = resolve; });
      await page.locator("#settings-submit").click();
      await typing();
      done();
      await drawn;
      await sleep(500);
    };
    const stored = async () => {
      const { settings } = await get("/api/settings");
      return ["OASA_MAX_RECORDERS", "OASA_PUBLIC_URL"].map((key) => settings.find((item) => item.key === key).value || "");
    };
    await recorders.fill("8");
    check("state after typing", await page.locator("#settings-changes").textContent(), "1 change is not saved yet.");
    await save(async () => {
      await recorders.fill("9");
      await address.fill("https://typed.example");
    });
    check("settings on the server after the first save", await stored(), ["8", ""]);
    check("settings typed while saving", [await recorders.inputValue(), await address.inputValue()], ["9", "https://typed.example"]);
    check("state after typing while saving", await page.locator("#settings-changes").textContent(), "2 changes are not saved yet.");
    await page.locator("#settings-password").fill(password);
    await save(async () => {});
    check("state after the second save", [await page.locator("#settings-changes").textContent(), await page.locator("#settings-submit").isVisible()], ["Everything is saved.", false]);
    await address.fill("https://other.example");
    await page.locator("#settings-undo").click();
    check("setting after Undo", [await address.inputValue(), await page.locator("#settings-changes").textContent()], ["https://typed.example", "Everything is saved."]);
    check("settings on the server after the second save", await stored(), ["9", "https://typed.example"]);
    check("settings shown after the second save", [await recorders.inputValue(), await address.inputValue()], ["9", "https://typed.example"]);
  },

  // Typed values, ticked "clear" boxes and "Use default" stay when the
  // settings are drawn again, and nothing is saved before Save.
  async settingsKept({ page, get }) {
    const setting = settingOf(page);
    await openSettings(page, "archiveorg");
    await setting("OASA_ARCHIVE_COLLECTION").locator("input").fill("my_collection");
    await view(page, "setup", "telegram");
    await setting("OASA_TELEGRAM_TOKEN").getByText("clear").click();
    await view(page, "setup", "recording");
    const recorders = setting("OASA_MAX_RECORDERS");
    await recorders.getByRole("button", { name: "Use default" }).click();
    await setting("OASA_MAX_INPUT_KBPS").locator("input").fill("320");
    await sleep(500);
    check("saved by Use default", (await get("/api/settings")).settings.filter((item) => item.source === "web").map((item) => item.key),
      ["OASA_MAX_RECORDERS", "OASA_TELEGRAM_TOKEN"]);
    const shown = () => page.evaluate(() => ({
      collection: $("setting-OASA_ARCHIVE_COLLECTION").value, bandwidth: $("setting-OASA_MAX_INPUT_KBPS").value, recorders: $("setting-OASA_MAX_RECORDERS").value,
      source: $("setting-OASA_MAX_RECORDERS").closest(".setting").querySelector(".source").textContent,
      clear: document.querySelector("[data-clear=OASA_TELEGRAM_TOKEN]").checked, changes: $("settings-changes").textContent }));
    const typed = { collection: "my_collection", bandwidth: "320", recorders: "0", source: "default", clear: true, changes: "4 changes are not saved yet." };
    check("before leaving", await shown(), typed);
    for (const [name, tab] of [["setup", "account"], ["stations"], ["setup", "config"]]) {
      await view(page, name, tab);
      const loaded = page.waitForResponse("**/api/settings");
      await view(page, "setup", "recording");
      await loaded;
      await sleep(300);
      check(`after ${tab || name}`, await shown(), typed);
    }
    check("groups with a dot", await page.locator("#setup-tabs .changed").evaluateAll((tabs) => tabs.map((tab) => tab.dataset.tab)), ["archiveorg", "telegram", "recording"]);
    check("dot of the menu", await page.locator("#menu .changed").getAttribute("data-page"), "setup");
    await page.locator("#settings-undo").click();
    check("after Undo", await shown(), { collection: "opensource_audio", bandwidth: "0", recorders: "7", source: "saved here", clear: false, changes: "Everything is saved." });
    check("dots after Undo", await page.locator("#setup-tabs .changed, #menu .changed").count(), 0);
  },

  // "Use default" after typing removes the saved value and stores no other.
  async settingsReset({ page, get }) {
    const setting = settingOf(page);
    const posts = [];
    page.on("request", (request) => { if (request.method() === "POST" && request.url().endsWith("/api/settings")) posts.push(request.postDataJSON()); });
    await openSettings(page, "archiveorg");
    await setting("OASA_ARCHIVE_COLLECTION").locator("input").fill("my_collection");
    await view(page, "setup", "recording");
    await setting("OASA_MAX_RECORDERS").locator("input").fill("5");
    await setting("OASA_MAX_RECORDERS").getByRole("button", { name: "Use default" }).click();
    await sleep(500);
    check("sent by Use default", posts, []);
    check("the other change", await page.locator("#setting-OASA_ARCHIVE_COLLECTION").inputValue(), "my_collection");
    await page.locator("#settings-submit").click();
    await page.locator("#settings-pending").waitFor({ state: "visible" });
    check("sent by Save", posts, [{ values: { OASA_ARCHIVE_COLLECTION: "my_collection" }, reset: ["OASA_MAX_RECORDERS"], password: "" }]);
    const stored = (await get("/api/settings")).settings.find((item) => item.key === "OASA_MAX_RECORDERS");
    check("on the server", [stored.source, stored.value], ["default", "0"]);
    // Typing takes the reset back.
    await view(page, "setup", "archiveorg");
    const collection = setting("OASA_ARCHIVE_COLLECTION");
    await collection.getByRole("button", { name: "Use default" }).click();
    await collection.locator("input").fill("other");
    await page.locator("#settings-submit").click();
    await sleep(700);
    check("sent after typing again", posts[1], { values: { OASA_ARCHIVE_COLLECTION: "other" }, reset: [], password: "" });
  },

  async settingsSecret({ page, get }) {
    const setting = settingOf(page);
    const posts = [];
    page.on("request", (request) => { if (request.method() === "POST" && request.url().endsWith("/api/settings")) posts.push(request.postDataJSON()); });
    await openSettings(page, "telegram");
    const row = setting("OASA_TELEGRAM_TOKEN");
    const field = row.locator("#setting-OASA_TELEGRAM_TOKEN");
    const clear = row.locator("[data-clear]");
    check("offers of the password manager", await field.getAttribute("autocomplete"), "off");
    await clear.check();
    await field.fill("123456:typed-token");
    check("clear after typing", await clear.isChecked(), false);
    await clear.check();
    check("the field after ticking clear", await field.inputValue(), "");
    check("Show without a typed value", await row.getByRole("button", { name: "Show" }).count(), 0);
    await field.fill("123456:new-token");
    await row.getByRole("button", { name: "Show" }).click();
    check("shown", [await field.getAttribute("type"), await row.getByRole("button", { name: "Show" }).getAttribute("aria-pressed")], ["text", "true"]);
    await row.getByRole("button", { name: "Show" }).click();
    check("hidden again", await field.getAttribute("type"), "password");
    await page.locator("#settings-password").fill(password);
    await page.locator("#settings-submit").click();
    await sleep(1000);
    check("sent", posts, [{ values: { OASA_TELEGRAM_TOKEN: "123456:new-token" }, reset: [], password }]);
    check("the field after saving", await field.inputValue(), "");
    check("still set", (await get("/api/settings")).settings.find((item) => item.key === "OASA_TELEGRAM_TOKEN").is_set, true);
  },

  // The server may want the password for a setting that has no lock.
  async settingsPassword({ page, get }) {
    await openSettings(page, "recording");
    let sent = 0;
    await page.route("**/api/settings", (route) => {
      if (route.request().method() !== "POST") return route.continue();
      sent++;
      const typed = route.request().postDataJSON().password;
      if (typed === password) return route.continue();
      return route.fulfill(typed ? { status: 401, json: { detail: "Wrong current password" } } : { status: 403, json: { detail: "Enter your current password to change protected settings" } });
    });
    const field = page.locator("#settings-password");
    const focus = () => page.evaluate(() => document.activeElement.id);
    await page.locator("#setting-OASA_MAX_RECORDERS").fill("8");
    check("password field before saving", await field.isVisible(), false);
    await page.locator("#settings-submit").click();
    await sleep(500);
    check("after the refusal: [field shown, focus, requests]", [await field.isVisible(), await focus(), sent], [true, "settings-password", 1]);
    await page.keyboard.type("not-the-password");
    await page.keyboard.press("Enter");
    await sleep(1000);
    check("after a wrong password: [field, focus, message, page]", [await field.inputValue(), await focus(), await page.locator("#notice").textContent(), await page.locator("#app").isVisible()],
      ["", "settings-password", "Wrong current password", true]);
    await page.keyboard.type(password);
    await page.keyboard.press("Enter");
    await sleep(1000);
    check("saved with Enter", (await get("/api/settings")).settings.find((item) => item.key === "OASA_MAX_RECORDERS").value, "8");
    check("password field after saving", [await field.isVisible(), await field.inputValue()], [false, ""]);
  },

  // The form with the caps is the only editor of its settings; the list
  // shows what the form saved.
  async settingsCaps({ page }) {
    const setting = settingOf(page);
    await openSettings(page, "storage");
    const row = setting("OASA_STORAGE_CAP");
    check("fields for the caps in the list", await page.locator(".settings-group[data-group='Data and storage caps']").locator("input, select, textarea").count(), 0);
    check("the cap", [await row.locator(".setting-value").textContent(), await row.locator(".source").textContent()], ["50GiB", "saved here"]);
    check("a choice in words", await setting("OASA_STORAGE_CAP_ACTION").locator(".setting-value").textContent(), "Stop: refuse new recordings and clips");
    await setting("OASA_DATA_CAP_IN").getByRole("link", { name: "Change the caps" }).click();
    check("focus after the link", await page.evaluate(() => [document.activeElement.id, location.hash]), ["usage-data-in", "#setup-storage"]);
    await page.locator("#usage-storage-cap").fill("80GiB");
    await page.locator("#usage-data-in").fill("1TB");
    await page.locator("#usage-form button", { hasText: "Save the caps" }).click();
    await sleep(1000);
    check("the list after saving", [await row.locator(".setting-value").textContent(), await setting("OASA_DATA_CAP_IN").locator(".setting-value").textContent(),
      await setting("OASA_DATA_CAP_IN").locator(".source").textContent()], ["80GiB", "1TB", "saved here"]);
    check("the bar waits for nothing", await page.locator("#settings-save").isVisible(), false);
  },

  // Every group is drawn once and has a place of its own.
  async settingsGroups({ page, get }) {
    await page.route("**/api/settings", async (route) => {
      const response = await route.fetch();
      const data = await response.json();
      const at = data.settings.findIndex((item) => item.key === "OASA_AUTOSTART");
      if (at >= 0) data.settings.push(...data.settings.splice(at, 1)); // away from its group
      return route.fulfill({ response, json: data });
    });
    await openSettings(page, "general");
    const groups = await page.locator(".settings-group legend").allTextContents();
    check("groups drawn twice", groups.filter((name, i) => groups.indexOf(name) !== i), []);
    check("the moved setting", await page.locator("#setting-OASA_AUTOSTART").evaluate((field) => field.closest("fieldset").dataset.group), "General");
    const names = [...new Set((await get("/api/settings")).settings.map((item) => item.group))];
    check("groups without a place", await page.evaluate((list) => list.filter((name) => !setupTabs.some((tab) => tab.groups.includes(name))), names), []);
    check("place of the track statistics", await page.evaluate(() => tabOfGroup("Track statistics")), "recording");
  },

  // After the logout nothing of the administrator is left in the page.
  async settingsLogout({ page }) {
    await openSettings(page, "telegram");
    // A changed token shows the password field.
    await page.locator("#setting-OASA_TELEGRAM_TOKEN").fill("123456:typed-token");
    await page.locator("#settings-password").fill(password);
    await page.locator("#usage-password").evaluate((input) => { input.value = "typed"; });
    // The field keeps the focus while the page is emptied, as when a session
    // ends while somebody types.
    await page.locator("#setting-OASA_TELEGRAM_TOKEN").fill("123456:typed-again");
    await page.evaluate(() => $("logout").click());
    await page.locator("#login-form").waitFor({ state: "visible" });
    const left = () => page.evaluate(() => ({ settings: $("settings-groups").children.length, data: settingsData,
      passwords: Array.from(document.querySelectorAll("input[type=password]")).filter((input) => input.value).map((input) => input.id),
      asks: !window.dispatchEvent(new Event("beforeunload", { cancelable: true })) }));
    check("after the logout", await left(), { settings: 0, data: null, passwords: [], asks: false });
    await page.locator("#identifier").fill("VIEWER-IDENTITY1");
    await page.locator("#password").fill(password);
    await page.locator("#login-form button").click();
    await page.locator("#app").waitFor({ state: "visible" });
    await sleep(1000);
    check("for the next user", await left(), { settings: 0, data: null, passwords: [], asks: false });
    check("dot of the menu for the next user", await page.locator("#menu .changed").count(), 0);
  },

  // The focus never falls to the document when a control of the bar goes.
  async settingsFocus({ page }) {
    const focus = () => page.evaluate(() => [document.activeElement.id, document.activeElement.getClientRects().length > 0]);
    await openSettings(page, "recording");
    const field = page.locator("#setting-OASA_MAX_RECORDERS");
    const recorders = settingOf(page)("OASA_MAX_RECORDERS");
    await field.fill("8");
    await page.locator("#settings-undo").focus();
    await page.keyboard.press("Enter");
    await sleep(300);
    check("after Undo", await focus(), ["setting-OASA_MAX_RECORDERS", true]);
    await field.fill("8");
    await page.locator("#settings-submit").focus();
    await page.keyboard.press("Enter");
    await sleep(1000);
    check("after Save", await focus(), ["settings-apply", true]);
    await recorders.getByRole("button", { name: "Use default" }).focus();
    await page.keyboard.press("Enter");
    await sleep(300);
    check("after Use default", await focus(), ["setting-OASA_MAX_RECORDERS", true]);
  },

  // While the worker restarts the page says so, and Apply cannot be pressed
  // again; what is typed meanwhile is not lost.
  async settingsApplying({ page }) {
    let applied = 0;
    let restarted = false;
    await page.route("**/api/settings/apply", (route) => { applied++; return route.fulfill({ status: 202, json: { status: "restarting" } }); });
    await page.route("**/api/settings", async (route) => {
      const response = await route.fetch();
      const data = await response.json();
      return route.fulfill({ response, json: restarted ? { ...data, started_at: "later", restart_pending: false } : data });
    });
    await openSettings(page, "recording");
    await page.locator("#settings-apply").click();
    await sleep(500);
    await page.locator("#setup-tabs button", { hasText: "Login" }).click();
    const state = () => page.evaluate(() => ({ text: $("settings-changes").textContent, shown: $("settings-changes").getClientRects().length > 0,
      waiting: $("settings-pending").getClientRects().length > 0, apply: $("settings-apply").disabled, save: $("settings-submit").disabled }));
    const busy = { text: "Applying the settings…", shown: true, waiting: false, apply: true, save: true };
    check("while applying", await state(), busy);
    await page.locator("#settings-apply").click({ force: true });
    await sleep(300);
    check("requests to apply", applied, 1);
    await view(page, "setup", "recording");
    await page.locator("#setting-OASA_MAX_INPUT_KBPS").fill("320");
    await page.evaluate(() => { window.sameDocument = true; document.activeElement.blur(); });
    check("while applying, with a change", await state(), busy);
    restarted = true;
    await sleep(2500);
    check("after the restart: [same page, typed, bar]", await page.evaluate(() => [window.sameDocument, $("setting-OASA_MAX_INPUT_KBPS").value, $("settings-changes").textContent, $("settings-apply").hidden]),
      [true, "320", "1 change is not saved yet.", true]);
  },

  // The bar shows one state at a time on every group of the settings, and
  // never covers the field in use.
  async settingsBar({ page }) {
    const shown = () => page.evaluate(() => ["settings-save", "settings-changes", "settings-pending", "settings-undo", "settings-submit", "settings-apply"].filter((id) => $(id).getClientRects().length > 0));
    await openSettings(page, "recording");
    check("nothing to do", await shown(), []);
    await page.locator("#setting-OASA_MAX_RECORDERS").fill("8");
    const unsaved = ["settings-save", "settings-changes", "settings-undo", "settings-submit"];
    check("unsaved", await shown(), unsaved);
    for (const tab of ["account", "config", "manage"]) {
      await view(page, "setup", tab);
      check(`unsaved, on ${tab}`, await shown(), unsaved);
    }
    await page.locator("#settings-submit").click();
    await sleep(1000);
    check("waiting, on manage", await shown(), ["settings-save", "settings-pending", "settings-apply"]);
    await view(page, "setup", "recording");
    await page.locator("#setting-OASA_MAX_RECORDERS").fill("9");
    check("waiting and unsaved", await shown(), unsaved);
    await view(page, "setup", "general");
    await page.locator("#setting-OASA_PUBLIC_URL").fill("https://typed.example"); // with the password field
    for (const [width, height] of [[1280, 720], [390, 844]]) {
      await page.setViewportSize({ width, height });
      await page.locator("#setting-OASA_AUTOSTART").focus();
      const covered = [];
      for (let i = 0; i < 25; i++) {
        await page.keyboard.press("Tab");
        const name = await page.evaluate(() => {
          const el = document.activeElement;
          if (!el.closest("#settings-groups")) return "";
          return el.getBoundingClientRect().bottom > $("settings-save").getBoundingClientRect().top ? el.id || el.textContent : "";
        });
        if (name) covered.push(name);
      }
      check(`covered by the bar at ${width}`, covered, []);
    }
  },

  // Refused values are shown at their settings, whether the page or the
  // server refuses them.
  async settingsErrors({ page }) {
    const posts = [];
    page.on("request", (request) => { if (request.method() === "POST" && request.url().endsWith("/api/settings")) posts.push(request.postDataJSON().values); });
    const marks = () => page.locator("#settings-groups [aria-invalid=true]").evaluateAll((fields) => fields.map((field) => [field.id.slice(8),
      field.getAttribute("aria-describedby").split(" ").map((id) => $(id)).find((el) => el.className === "setting-error")?.textContent]));
    const where = () => page.evaluate(() => [currentTab, document.activeElement.id, $("notice").textContent]);
    await openSettings(page, "guides");
    await page.locator("#setting-OASA_EPG_REFRESH").fill("1m");
    // The mark appears above this button, which must get its click all the same.
    await unfold(page, "Programme guide");
    await page.locator("#setting-OASA_EPG_DAYS_AHEAD").fill("99");
    check("marked when the field is left", await marks(), [["OASA_EPG_REFRESH", "Default refresh interval must be a duration between 15m and 168h, e.g. 6h"]]);
    await view(page, "setup", "account");
    await page.locator("#settings-submit").click();
    await sleep(300);
    check("sent with a wrong value", posts, []);
    check("the first wrong field", await where(), ["guides", "setting-OASA_EPG_REFRESH", ""]);
    const both = [["OASA_EPG_REFRESH", "Default refresh interval must be a duration between 15m and 168h, e.g. 6h"], ["OASA_EPG_DAYS_AHEAD", "Days ahead must be a whole number from 0 to 14"]];
    check("both are marked", await marks(), both);
    await view(page, "setup", "account");
    await view(page, "setup", "guides");
    await sleep(500);
    check("marked after leaving the group", await marks(), both);
    await page.locator("#setting-OASA_EPG_REFRESH").fill("12h");
    check("marked after an edit", (await marks()).map(([key]) => key), ["OASA_EPG_DAYS_AHEAD"]);
    await page.locator("#settings-undo").click();
    check("marked after Undo", await marks(), []);
    // What only the server knows.
    await view(page, "setup", "telegram");
    await page.locator("#setting-OASA_TELEGRAM_USERS").fill("somebody");
    await page.locator("#setting-OASA_TELEGRAM_ADMINS").fill("x");
    await view(page, "setup", "recording");
    await page.locator("#settings-submit").click();
    await sleep(700);
    check("refused by the server", await marks(), [["OASA_TELEGRAM_USERS", "Allowed user IDs must list at least one numeric user ID"], ["OASA_TELEGRAM_ADMINS", "Admin user IDs must be numeric user IDs"]]);
    check("the first refused field", await where(), ["telegram", "setting-OASA_TELEGRAM_USERS", ""]);
    await page.locator("#settings-undo").click();
    // The check of the whole configuration names a setting, or it does not.
    await view(page, "setup", "copies");
    await page.locator("#setting-OASA_S3_REGION").fill("refused");
    await page.locator("#settings-submit").click();
    await sleep(700);
    check("refused with a setting", await marks(), [["OASA_S3_REGION", "S3 region is refused"]]);
    check("its field", await where(), ["copies", "setting-OASA_S3_REGION", ""]);
    await page.locator("#setting-OASA_S3_REGION").fill("alone");
    await page.locator("#settings-submit").click();
    await sleep(700);
    check("refused without a setting", [await marks(), await page.locator("#notice").textContent()], [[], "These settings do not fit together"]);
  },

  // Every kind of field is read and written in the form that is saved.
  async settingsFields({ page, get }) {
    await openSettings(page, "general");
    let body;
    page.on("request", (request) => { if (request.method() === "POST" && request.url().endsWith("/api/settings")) body = request.postDataJSON(); });
    const autostart = page.locator("#setting-OASA_AUTOSTART");
    const state = settingOf(page)("OASA_AUTOSTART").locator(".state");
    check("on/off before", [await autostart.isChecked(), await state.textContent()], [true, "on"]);
    await autostart.uncheck();
    check("on/off after", await state.textContent(), "off");
    await page.locator("#settings-undo").click();
    check("on/off after Undo", [await autostart.isChecked(), await state.textContent()], [true, "on"]);
    await autostart.uncheck();
    await unfold(page, "Cloud");
    const stations = page.locator("#setting-OASA_STATIONS");
    await stations.fill("[\n  {\"slug\": \"one\"}");
    await stations.blur();
    check("JSON that is not complete", await stations.getAttribute("aria-invalid"), "true");
    await stations.fill("[\n  {\"slug\": \"one\"}\n]");
    await view(page, "setup", "speech");
    const engines = page.locator("#setting-OASA_TRANSCRIBE_ENGINES");
    const names = () => engines.locator("label").allTextContents();
    check("order before", await names(), ["1. whisper-local", "2. workers-ai", "openai-api"]);
    for (const name of ["whisper-local", "workers-ai"]) await engines.getByText(name).click();
    check("an empty order is wrong", (await settingOf(page)("OASA_TRANSCRIBE_ENGINES").locator(".setting-error").textContent()), "Automatic engine order must be one of: whisper-local, workers-ai, openai-api");
    for (const name of ["openai-api", "whisper-local"]) await engines.getByText(name).click();
    check("order after", await names(), ["2. whisper-local", "workers-ai", "1. openai-api"]);
    await unfold(page, "Transcription");
    await page.locator("#setting-OASA_SPEECH_MIN_SCORE").fill("0,75");
    await view(page, "setup", "recording");
    for (const name of ["radio-browser", "rcast", "onlinestream"]) await page.locator("#setting-OASA_STREAM_DIRECTORIES").getByText(name).click();
    await page.locator("#settings-password").fill(password);
    await page.locator("#settings-submit").click();
    await sleep(1000);
    check("sent", body.values, { OASA_AUTOSTART: "false", OASA_STREAM_DIRECTORIES: "none", OASA_TRANSCRIBE_ENGINES: "openai-api,whisper-local", OASA_SPEECH_MIN_SCORE: "0.75", OASA_STATIONS: "[{\"slug\":\"one\"}]" });
    check("message", await page.locator("#notice").textContent(), "Settings saved. Apply them to take effect.");
    check("everything is saved", await page.locator("#settings-changes").textContent(), "Everything is saved.");
    check("order drawn again", await names(), ["2. whisper-local", "workers-ai", "1. openai-api"]);
    check("on the server", (await get("/api/settings")).settings.filter((item) => item.source === "web").length, 5);
  },

  // Every setting of the server has the right field, and the page refuses a
  // value only where the server does, with the same words. The server lists
  // for each setting some values with its own answer.
  async settingsAll({ page, get }) {
    await openSettings(page, "recording");
    const items = (await get("/api/settings")).settings;
    const values = await get("/test/setting-values");
    const wrong = await page.evaluate(([list, tried]) => list.flatMap((item) => {
      const out = [];
      const expect = (what, got, want) => { if (JSON.stringify(got) !== JSON.stringify(want)) out.push([item.key, what, got, want]); };
      const row = rowOfSetting(item.key);
      const hint = $(`setting-${item.key}-hint`)?.textContent || "";
      if (item.help) expect("help", row.querySelector("small").textContent, item.help);
      if (item.kind !== "secret" && item.default) expect("default", hint.includes("default: "), true);
      if (item.max && item.kind !== "size") expect("range", hint.startsWith(`${item.min} – ${item.max}`), true);
      if (capsField(item.key)) return out;
      const field = settingFieldOf(row);
      const several = (item.kind === "order" || item.kind === "list") && Boolean(item.choices);
      const look = { bool: "checkbox", choice: "select-one", secret: "password", order: "choices" }[item.kind] || (several ? "choices" : item.multiline ? "textarea" : "text");
      expect("field", field.type || field.className, look);
      if (several) expect("choices", Array.from(field.querySelectorAll("input[type=checkbox]"), (box) => box.dataset.choice), item.choices);
      if (item.kind === "choice") expect("choices", Array.from(field.options, (option) => option.value), item.choices);
      if (item.kind === "secret") return out;
      for (const { value, detail } of tried[item.key]) {
        setFieldValue(field, value);
        const read = fieldValue(field);
        if (!detail) expect(`${value} read back`, read, item.kind === "bool" || item.multiline ? read : several && !value && item.key === "OASA_STREAM_DIRECTORIES" ? "none" : value);
        const problem = several || item.kind === "bool" || item.kind === "choice" ? "" : settingProblem(item, value);
        if (["number", "duration", "size"].includes(item.kind)) expect(`answer to ${value}`, problem, detail);
        else if (problem) expect(`answer to ${value}`, problem, detail);
      }
      undoRow(row);
      return out;
    }), [items, values]);
    check("settings that do not fit", wrong, []);
    check("changes left over", await page.evaluate(() => settingChanges().map((change) => change.key)), []);
  },

  // A row says what is allowed, the default, and where another value comes from.
  async settingsRows({ page }) {
    const setting = settingOf(page);
    await openSettings(page, "recording");
    for (const group of ["Recording", "Performance", "Security", "Transcription", "Backups and offload", "Archive.org"]) await page.evaluate((name) => toggleMore(name), group);
    const hint = (key) => page.evaluate((id) => $(id)?.textContent ?? null, `setting-${key}-hint`);
    const hints = { OASA_MAX_RECORDER_CPU: "0 – 100 · default: 80", OASA_SPEECH_SILENCE_DB: "-90 – -10 · default: -40", OASA_WHISPER_THREADS: "1 – 256",
      OASA_EPG_REFRESH: "15m – 168h · default: 6h", OASA_OFFLOAD_CACHE: "≥ 64MiB · default: 1GiB", OASA_AUTOSTART: "default: on", OASA_LANGUAGE: "default: English",
      OASA_BACKUP_DESTINATION: null, OASA_LLM_PROVIDERS: "default: workers-ai, local", OASA_S3_BUCKET: "default: empty", OASA_FTP_USER: null,
      OASA_TELEGRAM_TOKEN: null, OASA_STORAGE_CAP_ACTION: "default: Stop: refuse new recordings and clips" };
    const shown = {};
    for (const key of Object.keys(hints)) shown[key] = await hint(key);
    check("hints", shown, hints);
    const badges = (key) => setting(key).locator(".badge").evaluateAll((all) => all.filter((badge) => !badge.hidden).map((badge) => badge.textContent));
    const seen = {};
    for (const key of ["OASA_MAX_INPUT_KBPS", "OASA_MAX_RECORDERS", "OASA_S3_BUCKET", "OASA_MAX_RECORDER_CPU", "OASA_STORAGE", "OASA_FFMPEG"]) seen[key] = await badges(key);
    check("badges", seen, { OASA_MAX_INPUT_KBPS: [], OASA_MAX_RECORDERS: ["saved here", "waiting for Apply"], OASA_S3_BUCKET: ["saved here"],
      OASA_MAX_RECORDER_CPU: ["from environment"], OASA_STORAGE: ["environment only"], OASA_FFMPEG: ["environment only"] });
    check("fields that are fixed", await page.evaluate(() => ["OASA_FFMPEG", "OASA_STORAGE"].map((key) => $(`setting-${key}`).disabled)), [true, true]);
    const recorders = page.getByRole("textbox", { name: "Most recorders at once", exact: true });
    check("the name is without the key", await recorders.count(), 1);
    check("described by", await recorders.evaluate((field) => field.getAttribute("aria-describedby").split(" ").map((id) => $(id).textContent)),
      ["0 – 1000000 · default: 0", "0 to 1000000; 0 means no limit. Running recordings are never stopped by a limit."]);
    check("a setting without a hint and a help", await page.locator("#setting-OASA_FTP_USER").getAttribute("aria-describedby"), null);
    await recorders.fill("many");
    await recorders.blur();
    check("described by when refused", await recorders.getAttribute("aria-describedby"), "setting-OASA_MAX_RECORDERS-error setting-OASA_MAX_RECORDERS-hint setting-OASA_MAX_RECORDERS-help");
    await page.locator("#settings-undo").click();
    check("described by after Undo", await recorders.getAttribute("aria-describedby"), "setting-OASA_MAX_RECORDERS-hint setting-OASA_MAX_RECORDERS-help");
    // The word at a switch belongs to it.
    await view(page, "setup", "general");
    await setting("OASA_AUTOSTART").locator(".state").click();
    check("after a click on the word", await page.locator("#setting-OASA_AUTOSTART").isChecked(), false);
    await page.locator("#settings-undo").click();
    check("references without an element, ids twice", await page.evaluate(() => {
      const all = Array.from(document.querySelectorAll("[id]"), (el) => el.id);
      const missing = Array.from($("settings-groups").querySelectorAll("[aria-describedby], [aria-labelledby], [for]"))
        .flatMap((el) => ["aria-describedby", "aria-labelledby", "for"].flatMap((name) => (el.getAttribute(name) || "").split(" "))).filter((id) => id && !$(id));
      return [missing, all.filter((id, i) => all.indexOf(id) !== i)];
    }), [[], []]);
  },

  // The key is the address of its setting: from a row, after the login, with
  // Back, and for a setting that is folded away.
  async settingsAddress({ page }) {
    const where = () => page.evaluate(() => {
      const box = document.activeElement.getBoundingClientRect();
      return [location.hash, currentTab, document.activeElement.id, box.height > 0 && box.top >= 0 && box.bottom <= innerHeight];
    });
    await openSettings(page, "recording");
    await page.locator(".setting-key", { hasText: "OASA_MAX_INPUT_KBPS" }).click();
    await sleep(300);
    const first = ["#setup-OASA_MAX_INPUT_KBPS", "recording", "setting-OASA_MAX_INPUT_KBPS", true];
    check("after the link", await where(), first);
    await page.evaluate(() => { location.hash = "#setup-OASA_EPG_DAYS_AHEAD"; });
    await sleep(500);
    check("a folded setting of another group", await where(), ["#setup-OASA_EPG_DAYS_AHEAD", "guides", "setting-OASA_EPG_DAYS_AHEAD", true]);
    await page.goBack();
    await sleep(500);
    check("after Back", await where(), first);
    await page.evaluate(() => { location.hash = "#setup-OASA_STORAGE_CAP"; });
    await sleep(500);
    check("a setting of the caps form", await where(), ["#setup-OASA_STORAGE_CAP", "storage", "setting-OASA_STORAGE_CAP", true]);
    await page.evaluate(() => { location.hash = "#setup-OASA_NO_SUCH_SETTING"; });
    await sleep(500);
    check("an unknown setting", (await where()).slice(0, 2), ["#setup-storage", "storage"]);
    await page.evaluate(() => { location.hash = "#setup-OASA_LLM_TARGETS"; });
    await sleep(500);
    await page.locator("#logout").click();
    await page.locator("#login-form").waitFor({ state: "visible" });
    await page.evaluate(() => { location.hash = "#setup-OASA_LLM_TARGETS"; });
    await page.locator("#identifier").fill("TEST-IDENTITY-01");
    await page.locator("#password").fill(password);
    await page.locator("#login-form button").click();
    await page.locator("#settings-groups .setting").first().waitFor({ state: "attached" });
    await sleep(1000);
    check("after the login", await where(), ["#setup-OASA_LLM_TARGETS", "speech", "setting-OASA_LLM_TARGETS", true]);
    // Leaving before the settings are there must not bring the page back.
    await page.route("**/api/settings", async (route) => { await sleep(1000); return route.continue(); });
    await page.reload();
    await page.waitForFunction(() => currentPage === "setup" && wantedSetting);
    await view(page, "listen");
    await sleep(2000);
    check("after leaving at once", await page.evaluate(() => [currentPage, location.hash]), ["listen", "#listen"]);
  },

  // Settings for tuning wait under "More options" while nobody changed them.
  async settingsMore({ page }) {
    await openSettings(page, "guides");
    const more = page.locator(".settings-group[data-group='Programme guide'] .more");
    const shown = () => page.locator(".settings-group[data-group='Programme guide'] .setting").evaluateAll((rows) => rows.filter((row) => row.getClientRects().length > 0).map((row) => row.dataset.setting));
    const state = async () => [await more.textContent(), await more.getAttribute("aria-expanded")];
    const basic = ["OASA_EPG", "OASA_EPG_REFRESH", "OASA_EPG_CLIP_PADDING", "OASA_EPG_ALLOW_PRIVATE"]; // the last one is saved
    check("folded", [await shown(), await state()], [basic, ["More options (2)", "false"]]);
    await more.focus();
    await page.keyboard.press("Enter");
    check("unfolded with the keyboard", [await shown(), await state()], [[...basic, "OASA_EPG_DAYS_AHEAD", "OASA_EPG_RETRY_MAX"], ["More options (2)", "true"]]);
    check("focus stays", await page.evaluate(() => document.activeElement.className), "more");
    await page.reload();
    await page.waitForFunction(() => $("settings-groups").children.length > 0);
    await sleep(500);
    check("remembered", await state(), ["More options (2)", "true"]);
    await page.locator("#setting-OASA_EPG_DAYS_AHEAD").fill("3");
    await more.click();
    check("folded with a change", [await shown(), (await state())[1]], [[...basic, "OASA_EPG_DAYS_AHEAD"], "false"]);
    await page.locator("#setting-OASA_EPG_DAYS_AHEAD").fill("2");
    check("set back while it is used", (await shown()).length, 5);
    await page.locator("#setting-OASA_EPG_DAYS_AHEAD").fill("3");
    await page.locator("#settings-undo").focus();
    await page.keyboard.press("Enter");
    check("after Undo: [rows, focus is on the page]", [await shown(), await page.evaluate(() => document.activeElement !== document.body)], [basic, true]);
    await more.click();
    await page.locator("#setting-OASA_EPG_DAYS_AHEAD").fill("99");
    await more.click();
    await page.locator("#settings-submit").click();
    await sleep(300);
    check("a refused value is shown", await page.evaluate(() => document.activeElement.id), "setting-OASA_EPG_DAYS_AHEAD");
    await page.locator("#setting-OASA_EPG_DAYS_AHEAD").fill("5");
    await page.keyboard.press("Enter");
    await sleep(1000);
    check("a saved one is among the others", [await shown(), await state()],
      [["OASA_EPG", "OASA_EPG_REFRESH", "OASA_EPG_DAYS_AHEAD", "OASA_EPG_CLIP_PADDING", "OASA_EPG_ALLOW_PRIVATE", "OASA_EPG_RETRY_MAX"], ["More options (1)", "true"]]);
    check("focus after saving", await page.evaluate(() => document.activeElement.id), "setting-OASA_EPG_DAYS_AHEAD");
    check("nothing from the environment only is folded", await page.evaluate(() => [...settingItems.values()].filter((item) => item.advanced && item.bootstrap).map((item) => item.key)), []);
  },

  // No row is wider than its place, whatever is in it.
  async settingsWidths({ page }) {
    await openSettings(page, "general");
    await page.evaluate(() => {
      for (const more of document.querySelectorAll(".more")) toggleMore(more.closest("fieldset").dataset.group);
      for (const row of settingRows()) markSetting(row, "OASA_A_VERY_LONG_NAME_WITHOUT_ANY_SPACE_THAT_WOULD_NOT_FIT must be a whole number from 0 to 1000000");
      for (const el of document.querySelectorAll(".setting button, .setting .badge")) el.hidden = false;
      drawSettingChanges = () => {}; // everything a row can have stays visible
    });
    for (const width of [320, 360, 390, 480, 640, 768, 927, 929, 1000, 1024, 1100, 1280, 1440, 1600]) {
      await page.setViewportSize({ width, height: 800 });
      for (const tab of ["archiveorg", "telegram", "recording", "storage", "copies", "guides", "speech", "servers", "general"]) {
        await view(page, "setup", tab);
        check(`${tab} at ${width}`, await page.evaluate(() => {
          const place = $("settings-groups").getBoundingClientRect();
          const wide = document.documentElement.scrollWidth - document.documentElement.clientWidth;
          const out = Array.from(document.querySelectorAll("#settings-groups *")).filter((el) => {
            const box = el.getBoundingClientRect();
            return box.width > 0 && el.tagName !== "OPTION" && (box.right > place.right + 1 || box.left < place.left - 1);
          });
          return [Math.max(0, wide), out.slice(0, 5).map((el) => `${el.tagName} ${el.className} ${el.closest(".setting")?.dataset.setting}`)];
        }), [0, []]);
      }
    }
  },

  // A thousands comma is not a decimal comma, spaces are not a new secret,
  // languages are listed by their own names, and on a phone the player does
  // not cover the save bar.
  async settingsReview({ page }) {
    await openSettings(page, "speech");
    await unfold(page, "Transcription");
    const budget = page.locator("#setting-OASA_WORKERS_AI_DAILY_NEURONS");
    const shown = await budget.inputValue();
    await budget.fill("9,500");
    await budget.blur();
    check("9,500 neurons: [sent as, refused]", await page.evaluate(() => [fieldValue($("setting-OASA_WORKERS_AI_DAILY_NEURONS")),
      Boolean($("setting-OASA_WORKERS_AI_DAILY_NEURONS").closest(".setting").querySelector(".setting-error"))]), ["9,500", true]);
    await budget.fill(shown);
    const score = page.locator("#setting-OASA_SPEECH_MIN_SCORE");
    const shownScore = await score.inputValue();
    await score.fill("0,125");
    check("a decimal comma", await page.evaluate(() => fieldValue($("setting-OASA_SPEECH_MIN_SCORE"))), "0.125");
    await score.fill(shownScore);

    await view(page, "setup", "telegram");
    await page.locator("#setting-OASA_TELEGRAM_TOKEN").fill("   ");
    check("changes after typing spaces into a secret", await page.evaluate(() => settingChanges().map((change) => change.key)), []);
    await page.locator("#setting-OASA_TELEGRAM_TOKEN").fill("");

    const names = await page.evaluate(() => [...$("setting-OASA_LANGUAGE").options].map((option) => option.textContent));
    check("languages under their own names", ["Magyar", "Deutsch"].filter((name) => !names.includes(name)), []);

    await page.setViewportSize({ width: 390, height: 844 });
    await view(page, "setup", "general");
    await page.locator("#setting-OASA_PUBLIC_URL").fill("https://typed.example");
    await page.evaluate(() => {
      $("player-station").textContent = "Alpha";
      $("player").hidden = false;
    });
    await sleep(500);
    check("save bar above the player", await page.evaluate(() => {
      const bar = $("settings-save").getBoundingClientRect();
      const player = $("player").getBoundingClientRect();
      return [bar.height > 0, bar.top >= 0, bar.bottom <= player.top + 1];
    }), [true, true, true]);
  },

  // The reload after "Apply now" must not throw away what is typed into a
  // form that is saved on its own.
  async applyKeepsForms({ page }) {
    let restarted = false;
    await page.route("**/api/settings/apply", (route) => route.fulfill({ status: 202, json: { status: "restarting" } }));
    await page.route("**/api/settings", async (route) => {
      const response = await route.fetch();
      const data = await response.json();
      return route.fulfill({ response, json: restarted ? { ...data, started_at: "later", restart_pending: false } : data });
    });
    await openSettings(page, "storage");
    await settingOf(page)("OASA_DATA_CAP_IN").getByRole("link", { name: "Change the caps" }).click();
    const cap = page.locator("#usage-storage-cap");
    const stored = await cap.inputValue();
    const questioned = () => page.evaluate(() => !window.dispatchEvent(new Event("beforeunload", { cancelable: true })));
    await cap.fill("40GiB");
    await cap.fill(stored);
    check("typed back: leaving is not questioned", await questioned(), false);
    await cap.fill("40GiB");
    check("leaving the page is questioned", await questioned(), true);
    await page.evaluate(() => { window.sameDocument = true; });
    await page.locator("#settings-apply").click();
    restarted = true;
    await sleep(2500);
    check("after the restart: [same page, typed cap]", await page.evaluate(() => [window.sameDocument === true,
      $("usage-storage-cap").value]), [true, "40GiB"]);
  },

  // The search and the buttons beside it show settings of all groups, which
  // can be changed and saved right there.
  async settingsSearch({ page, get }) {
    const setting = settingOf(page);
    const search = page.locator("#settings-search");
    // In one step: the rows may be drawn again at any time.
    const shown = () => page.evaluate(() => Array.from($("settings-groups").querySelectorAll(".setting")).filter((row) => row.getClientRects().length > 0).map((row) => row.dataset.setting));
    const place = () => page.evaluate(() => [$("settings-section").hidden, Array.from(document.querySelectorAll("#setup-panels > .panel")).filter((panel) => !panel.hidden).length,
      $("setup-tabs").querySelector("[aria-current=true]")?.dataset.tab ?? null]);
    const found = () => page.locator("#settings-found").textContent();
    const total = (await get("/api/settings")).settings.length;
    // From a group without settings, by words of the name, the key and the group.
    await view(page, "setup", "account");
    await search.fill("TRANSCRIPTION  threads");
    await sleep(500);
    check("both words", await shown(), ["OASA_WHISPER_THREADS", "OASA_TRANSCRIBE_PARALLEL"]);
    check("one place while searching", await place(), [false, 1, null]);
    check("how many", await found(), `2 of ${total} settings`);
    check("headings", await page.locator(".settings-group legend").evaluateAll((all) => all.filter((legend) => legend.getClientRects().length > 0).map((legend) => legend.textContent)), ["Speech and AI › Transcription", "Recording and server load › Performance"]);
    await search.fill("max recorders");
    check("a key with spaces", await shown(), ["OASA_MAX_RECORDERS"]);
    await search.fill("oasa_max_recorders");
    check("a key", await shown(), ["OASA_MAX_RECORDERS"]);
    await search.fill("6 hours, or longer");
    check("words of the help", await shown(), ["OASA_ARCHIVE_MIN_KBPS"]);
    await search.fill("nothing has this name");
    check("nothing found", [await shown(), await found()], [[], "No results."]);
    // The caps keep their one editor.
    await search.fill("storage_cap_action");
    check("a cap", [await shown(), await setting("OASA_STORAGE_CAP_ACTION").locator("input, select").count(), await setting("OASA_STORAGE_CAP_ACTION").getByRole("link", { name: "Change the caps" }).isVisible()],
      [["OASA_STORAGE_CAP_ACTION"], 0, true]);
    // A change made among the results; a refused one does not end the search.
    await search.fill("days ahead");
    await search.press("Enter");
    check("Enter goes to the first one", await page.evaluate(() => document.activeElement.id), "setting-OASA_EPG_DAYS_AHEAD");
    await page.keyboard.press("ControlOrMeta+A");
    await page.keyboard.type("99");
    await page.locator("#settings-submit").click();
    await sleep(300);
    check("after the refusal", [await shown(), await search.inputValue(), await page.evaluate(() => document.activeElement.id), await setting("OASA_EPG_DAYS_AHEAD").locator(".setting-error").count()],
      [["OASA_EPG_DAYS_AHEAD"], "days ahead", "setting-OASA_EPG_DAYS_AHEAD", 1]);
    await page.keyboard.press("ControlOrMeta+A");
    await page.keyboard.type("5");
    await page.locator("#settings-submit").click();
    await page.locator("#settings-pending").waitFor({ state: "visible" });
    check("after saving", [await shown(), (await get("/api/settings")).settings.find((item) => item.key === "OASA_EPG_DAYS_AHEAD").value], [["OASA_EPG_DAYS_AHEAD"], "5"]);
    await search.press("Escape");
    check("after Escape", [await search.inputValue(), await found(), await place()], ["", "", [true, 1, "account"]]);
    // The buttons with the origins.
    const filter = (name) => page.locator("#settings-filters").getByRole("button", { name });
    check("buttons", await page.locator("#settings-filters button").evaluateAll((all) => all.filter((el) => !el.hidden).map((el) => el.textContent)), ["saved here 4", "from environment 4"]);
    await filter(/^from environment/).click();
    check("from the environment", [(await shown()).sort(), await filter(/^from environment/).getAttribute("aria-pressed")], [["OASA_FFMPEG", "OASA_LOCKED_SETTINGS", "OASA_MAX_RECORDER_CPU", "OASA_STORAGE"], "true"]);
    await filter(/^from environment/).click();
    check("pressed again", [await place(), await filter(/^from environment/).getAttribute("aria-pressed")], [[true, 1, "account"], "false"]);
    await filter(/^from environment/).click();
    await search.fill("recorder");
    check("with a word", await shown(), ["OASA_MAX_RECORDER_CPU"]);
    await search.fill("");
    await filter(/^saved here/).click();
    check("saved here", (await shown()).sort(), ["OASA_EPG_ALLOW_PRIVATE", "OASA_EPG_DAYS_AHEAD", "OASA_MAX_RECORDERS", "OASA_S3_BUCKET"]);
    await page.locator("#setting-OASA_MAX_RECORDERS").fill("9");
    await page.locator("#setting-OASA_S3_BUCKET").fill("other-bucket");
    await filter(/^not saved 2$/).click();
    check("not saved", (await shown()).sort(), ["OASA_MAX_RECORDERS", "OASA_S3_BUCKET"]);
    await page.locator("#settings-undo").focus();
    await page.keyboard.press("Enter");
    check("the list of what is not saved ends with Undo", [await place(), await filter(/^not saved/).count(), await page.evaluate(() => document.activeElement !== document.body)], [[true, 1, "account"], 0, true]);
    // The key leads to the place of a setting that was found.
    await search.fill("days ahead");
    await page.locator(".setting-key", { hasText: "OASA_EPG_DAYS_AHEAD" }).click();
    await sleep(300);
    const there = [["", "guides"], "#setup-OASA_EPG_DAYS_AHEAD", "setting-OASA_EPG_DAYS_AHEAD"];
    const where = () => page.evaluate(() => [[$("settings-search").value, currentTab], location.hash, document.activeElement.id]);
    check("the link of a result", await where(), there);
    await search.fill("days ahead");
    await page.locator(".setting-key", { hasText: "OASA_EPG_DAYS_AHEAD" }).click();
    await sleep(300);
    check("the link that the address has already", await where(), there);
    // The search does not lose the place on the page.
    await view(page, "setup", "recording");
    await sleep(500);
    await page.evaluate(() => window.scrollTo(0, 900));
    await search.fill("telegram token");
    check("the results are on the screen", await setting("OASA_TELEGRAM_TOKEN").evaluate((row) => row.getBoundingClientRect().top >= 0 && row.getBoundingClientRect().bottom <= innerHeight), true);
    await search.fill("");
    check("scroll position afterwards", await page.evaluate(() => [currentTab, Math.round(scrollY)]), ["recording", 900]);
    // In another language, without its accents.
    await page.addInitScript(() => localStorage.setItem("oasa-language", "hu"));
    await page.reload();
    await page.waitForFunction(() => $("settings-groups").children.length > 0);
    await sleep(500);
    const label = await page.evaluate(() => t("Most recorders at once"));
    check("the label has accents", label !== label.normalize("NFD").replace(/\p{M}/gu, ""), true);
    await search.fill(label.normalize("NFD").replace(/\p{M}/gu, "").toUpperCase());
    check("without accents", await shown(), ["OASA_MAX_RECORDERS"]);
    check("letters that are not a letter with an accent", await page.evaluate(() => plain("Łódź, Straße")), "lodz, strasse");
    await page.locator("#logout").click();
    await page.locator("#login-form").waitFor({ state: "visible" });
    check("the search after the logout", await search.inputValue(), "");
  },

  // The parts of a group are one click away, the arrow keys move in the list
  // of the groups, and a group starts at its first line.
  async settingsNavigation({ page }) {
    const parts = page.locator("#setup-parts a");
    const inView = (selector) => page.locator(selector).first().evaluate((el) => {
      const box = el.getBoundingClientRect();
      const list = $("setup-select").getBoundingClientRect();
      return box.height > 0 && box.top >= list.bottom && box.bottom <= innerHeight;
    });
    await openSettings(page, "recording");
    check("parts of Recording", await parts.allTextContents(), ["Recording", "Stream finder", "Track statistics", "Performance", "Capacity and load"]);
    for (const [name, selector] of [["Capacity and load", "#capacity-details > summary"], ["Track statistics", "[data-group='Track statistics'] > legend"]]) {
      await parts.getByText(name, { exact: true }).click();
      check(`${name}: [on the screen, focus]`, [await inView(selector), await page.locator(selector).evaluate((el) => el === document.activeElement)], [true, true]);
    }
    check("the address stays", await page.evaluate(() => location.hash), "#setup-recording");
    const all = {};
    for (const tab of await page.evaluate(() => visibleTabs().map((other) => other.id))) {
      await view(page, "setup", tab);
      all[tab] = (await parts.allTextContents()).join(", ");
    }
    check("parts of every group", all, { archiveorg: "", telegram: "", recording: "Recording, Stream finder, Track statistics, Performance, Capacity and load",
      storage: "Storage, Data and storage caps, Retention and storage, Data and storage", copies: "Storage destinations, Backups and offload, Recent backups",
      guides: "Programme guide, Programme guide sources", speech: "Transcription, AI", servers: "Observed servers, Servers and mounts",
      general: all.general, manage: "", config: "", account: "" });
    check("General has its groups", all.general.split(", ").sort(), ["Cloud", "General", "Hybrid frontend", "Network", "Security"]);

    // Keys in the list of the groups.
    const focus = () => page.evaluate(() => document.activeElement.dataset.tab || document.activeElement.textContent);
    await view(page, "setup", "telegram");
    await page.locator("#setup-tabs button[data-tab=telegram]").focus();
    for (const [key, want] of [["ArrowDown", "recording"], ["ArrowUp", "telegram"], ["ArrowUp", "archiveorg"], ["ArrowUp", "account"], ["ArrowDown", "archiveorg"], ["End", "account"], ["Home", "archiveorg"], ["ArrowDown", "telegram"], ["ArrowDown", "recording"]]) {
      await page.keyboard.press(key);
      check(`focus after ${key}`, await focus(), want);
    }
    check("the arrow keys open nothing", await page.evaluate(() => currentTab), "telegram");
    await page.keyboard.press("Enter");
    check("Enter opens the group", [await page.evaluate(() => currentTab), await focus()], ["recording", "recording"]);
    await page.keyboard.press("Tab");
    check("the next stop is the first part", await focus(), "Recording");
    await page.keyboard.press("Shift+Tab");
    check("one stop for the list", await focus(), "recording");
    await page.keyboard.press("ArrowDown");
    await page.keyboard.press("Tab");
    check("the stop is the open group again", await page.evaluate(() => tabButtons().filter((el) => el.tabIndex === 0).map((el) => el.dataset.tab)), ["recording"]);

    // Another group starts at its first line, also on a phone, where one list
    // field stays on the screen.
    const first = () => page.evaluate(() => {
      const legend = Array.from(document.querySelectorAll("#settings-groups legend")).find((el) => el.getClientRects().length > 0);
      const box = legend.getBoundingClientRect();
      return [currentTab, box.top >= $("setup-select").getBoundingClientRect().bottom && box.top < innerHeight / 2];
    });
    await page.evaluate(() => window.scrollTo(0, 1500));
    await page.locator("#setup-tabs button[data-tab=speech]").click();
    check("start of the group on a computer", await first(), ["speech", true]);
    await page.setViewportSize({ width: 390, height: 844 });
    await view(page, "setup", "recording");
    await sleep(300);
    check("the strip of buttons on a phone", await page.locator("#setup-tabs button").first().isVisible(), false);
    await page.evaluate(() => { notice(""); window.scrollTo(0, 2500); }); // the test's recorder has no load to show
    const select = page.locator("#setup-select");
    check("the list while scrolling", await select.evaluate((el) => [el.selectedOptions[0].textContent, Math.round(el.getBoundingClientRect().top) <= 10, el.getBoundingClientRect().top >= 0]), ["Recording and server load", true, true]);
    await select.selectOption("speech");
    await sleep(300);
    check("start of the group on a phone", await first(), ["speech", true]);
    check("address", await page.evaluate(() => location.hash), "#setup-speech");
    await parts.getByText("AI", { exact: true }).click();
    check("a part on a phone", await inView("[data-group=AI] > legend"), true);
    await page.evaluate(() => { location.hash = "#setup-account"; });
    await sleep(300);
    check("the list follows the address", await select.inputValue(), "account");
    // Its entries carry the dots, and a message does not cover it.
    await view(page, "setup", "recording");
    await page.locator("#setting-OASA_MAX_INPUT_KBPS").fill("320");
    check("dots in the list", await select.locator("option").evaluateAll((options) => options.filter((option) => option.textContent.endsWith("•")).map((option) => option.value)), ["recording"]);
    await page.evaluate(() => { window.scrollTo(0, 2000); notice("A message that needs more than one line on the narrow screen of a phone, because it is long."); });
    check("the list below a message", await select.evaluate((el) => el.getBoundingClientRect().top >= $("notice").getBoundingClientRect().bottom), true);
    await page.locator("#settings-undo").click();
    check("the list after the message", await select.evaluate((el) => el.getBoundingClientRect().top <= 10), true);
    check("dots after Undo", await select.locator("option", { hasText: "•" }).count(), 0);

    // The help has two lines until its setting is used.
    const help = settingOf(page)("OASA_FFMPEG_THREADS").locator("small");
    await view(page, "setup", "telegram");
    const long = settingOf(page)("OASA_TELEGRAM_DOWNLOADS").locator("small");
    const cut = () => long.evaluate((el) => el.scrollHeight > el.clientHeight + 1);
    check("the help is folded", await cut(), true);
    await long.click();
    check("the help after a tap", await cut(), false);
    await long.click();
    check("the help after another tap", await cut(), true);
    await page.locator("#setting-OASA_TELEGRAM_DOWNLOADS").focus();
    check("the help of the field in use", await cut(), false);
    await page.locator("#setting-OASA_TELEGRAM_USERS").focus();
    check("the help does not fold under the finger", await cut(), false);
    await page.setViewportSize({ width: 1280, height: 720 });
    await view(page, "setup", "recording");
    check("the help on a computer", await help.evaluate((el) => el.scrollHeight > el.clientHeight + 1), false);
  },

  // What this browser remembers: colours, the zone of the times, and the
  // speed and volume of the player.
  async preferences({ page }) {
    const stored = (key) => page.evaluate((name) => localStorage.getItem(name), key);
    const colours = () => page.evaluate(() => [getComputedStyle(document.documentElement).colorScheme, getComputedStyle(document.body).backgroundColor]);
    const [light, dark] = [["light", "rgb(255, 255, 255)"], ["dark", "rgb(15, 26, 28)"]];
    check("colours of the device", await colours(), ["light dark", light[1]]);
    await page.emulateMedia({ colorScheme: "dark" });
    check("colours of a dark device", await colours(), ["light dark", dark[1]]);
    await page.locator("#theme").selectOption("light");
    check("light on a dark device", [await colours(), await stored("oasa-theme")], [light, "light"]);
    await page.emulateMedia({ colorScheme: "light" });
    await page.locator("#theme").selectOption("dark");
    check("dark on a light device", await colours(), dark);
    // The other scripts are not needed for the colours of the first picture.
    // Those after app.js fail without it.
    expectedErrors.add("$ is not defined");
    await page.route("**/assets/app.js", (route) => route.abort());
    await page.reload();
    check("dark before the page works", await colours(), dark);
    await page.unroute("**/assets/app.js");
    await page.reload();
    await page.locator("#app").waitFor({ state: "visible" });
    expectedErrors.delete("$ is not defined");
    check("the choice after a reload", await page.locator("#theme").inputValue(), "dark");
    await page.setViewportSize({ width: 360, height: 740 });
    check("the choice on a phone", await page.locator("#theme").evaluate((el) => { const box = el.getBoundingClientRect(); return document.elementFromPoint(box.x + box.width / 2, box.y + box.height / 2) === el; }), true);
    await page.setViewportSize({ width: 1280, height: 720 });
    await page.evaluate(() => localStorage.setItem("oasa-theme", "no such colours"));
    await page.reload();
    check("an unknown value", [await page.locator("#theme").inputValue(), (await colours())[0]], ["auto", "light dark"]);

    // A device in India: UTC+05:30.
    const context = await page.context().browser().newContext({ viewport: { width: 1280, height: 720 }, timezoneId: "Asia/Kolkata", storageState: await page.context().storageState() });
    const abroad = await context.newPage();
    failOnPageErrors(abroad);
    const sound = Buffer.alloc(44 + 8000 * 60, 128); // a minute of silence
    sound.write("RIFF", 0); sound.writeUInt32LE(sound.length - 8, 4); sound.write("WAVEfmt ", 8); sound.writeUInt32LE(16, 16); sound.writeUInt16LE(1, 20); sound.writeUInt16LE(1, 22);
    sound.writeUInt32LE(8000, 24); sound.writeUInt32LE(8000, 28); sound.writeUInt16LE(1, 32); sound.writeUInt16LE(8, 34); sound.write("data", 36); sound.writeUInt32LE(sound.length - 44, 40);
    await abroad.route("**/api/timeshift/resolve?*", async (route) => { const response = await route.fetch(); return route.fulfill({ response, json: { ...(await response.json()), stream_url: "/test/sound.wav", offset_seconds: 0 } }); });
    await abroad.route("**/test/sound.wav", (route) => route.fulfill({ contentType: "audio/wav", body: sound }));
    await abroad.goto(`${url}/#listen`);
    await abroad.locator("#app").waitFor({ state: "visible" });
    await loadDay(abroad, "2026-03-01");
    await abroad.locator("#play-details").evaluate((details) => { details.open = true; });
    const times = () => abroad.evaluate(() => [$("play-time").value.slice(0, 16), $("segment-rows").textContent.includes("15:30:00"), document.querySelector(".zone-hint").textContent]);
    await abroad.locator("#play-time").fill("2026-03-01T10:00:00");
    check("times of the station", await times(), ["2026-03-01T10:00", false, "UTC"]);
    await abroad.locator("#time-mode").selectOption({ label: "This device's time zone" });
    const india = await abroad.evaluate(() => new Intl.DateTimeFormat().resolvedOptions().timeZone);
    check("times of this device", await times(), ["2026-03-01T15:30", true, `${india} (UTC+05:30)`]);
    const asked = abroad.waitForRequest("**/api/timeshift/resolve?*");
    await abroad.locator("#play").click();
    check("the moment that is played", new URL((await asked).url()).searchParams.get("target_time"), "2026-03-01T10:00:00.000Z");
    await abroad.waitForFunction(() => $("audio").readyState > 0);
    await abroad.waitForFunction(() => $("player-time").textContent !== "");
    check("the player's clock", (await abroad.locator("#player-time").textContent()).endsWith("UTC+05:30"), true);

    // The speed stays when the next recording is loaded, and after a reload.
    const speed = () => abroad.evaluate(() => [$("audio").playbackRate, $("player-speed").value, localStorage.getItem("oasa-player-speed")]);
    check("speeds", [await abroad.locator("#player-speed option").allTextContents(), await speed()], [["0.75×", "1×", "1.25×", "1.5×", "2×"], [1, "1", null]]);
    await abroad.getByRole("combobox", { name: "Speed", exact: true }).selectOption("1.5");
    await sleep(200);
    check("after choosing a speed", await speed(), [1.5, "1.5", "1.5"]);
    await abroad.evaluate(() => { $("audio").volume = 0.25; $("audio").muted = true; });
    const again = async () => {
      const loaded = abroad.evaluate(() => new Promise((resolve) => { $("audio").addEventListener("loadedmetadata", () => resolve(), { once: true }); }));
      await abroad.locator("#play").click();
      await loaded;
      await sleep(200);
    };
    await again();
    check("speed of the next recording", await speed(), [1.5, "1.5", "1.5"]);
    await abroad.evaluate(() => { $("audio").playbackRate = 0.5; });
    await sleep(200);
    check("a speed of the browser's own menu", await speed(), [0.5, "", "1.5"]);
    await abroad.reload();
    await abroad.locator("#app").waitFor({ state: "visible" });
    await loadDay(abroad, "2026-03-01");
    await abroad.locator("#play-details").evaluate((details) => { details.open = true; });
    await abroad.locator("#play-time").fill("2026-03-01T15:30:00");
    await again();
    check("after a reload: [speed, volume, muted, zone]", [await speed(), await abroad.evaluate(() => [$("audio").volume, $("audio").muted, $("time-mode").value])], [[1.5, "1.5", "1.5"], [0.25, true, "browser"]]);
    for (const wrong of ["{\"volume\":7}", "null", "loud"]) {
      await abroad.evaluate((value) => { localStorage.setItem("oasa-player-volume", value); localStorage.setItem("oasa-player-speed", "100"); localStorage.setItem("oasa-time-mode", "mars"); }, wrong);
      await abroad.reload();
      await abroad.locator("#app").waitFor({ state: "visible" });
      check(`values that mean nothing (${wrong})`, await abroad.evaluate(() => [$("audio").volume, $("audio").muted, $("audio").defaultPlaybackRate, $("time-mode").value]), [1, false, 1, "station"]);
    }
    await context.close();
  },

  // The panel names everything the bot needs in the mode it starts with.
  async telegramHint({ page }) {
    await openSettings(page, "telegram");
    const text = await page.locator("#telegram-panel p").textContent();
    check("the panel names [webhook secret, polling]", ["webhook secret", "polling"].map((word) => text.includes(word)), [true, true]);
  },

  // A tab in the background does not poll; it is up to date again as soon as
  // it is shown.
  async hiddenTab({ page, poll }) {
    let loads = 0;
    page.on("request", (request) => { if (request.url().endsWith("/api/stations")) loads++; });
    await poll();
    check("polls while visible", loads >= 1, true);
    await page.evaluate(() => { Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" }); document.dispatchEvent(new Event("visibilitychange")); });
    loads = 0;
    await page.clock.runFor(35000);
    await sleep(700);
    check("polls while hidden", loads, 0);
    await page.waitForFunction(() => !polling);
    await page.evaluate(() => { delete document.visibilityState; document.dispatchEvent(new Event("visibilitychange")); });
    await sleep(500);
    check("loads when it is shown again", loads, 1);
  },

  async stationSwitch({ page }) {
    await loadDay(page, "2026-01-01");
    await page.getByText("Alpha spoken words").first().waitFor({ state: "attached" });
    await page.locator("#transcript-pane").evaluate((pane) => { pane.open = true; });
    await sleep(700);
    // A translation that is still on its way when the station changes.
    await page.locator("#llm-transcript-lang").selectOption("hu");
    await page.locator("#station-select").selectOption({ label: "Beta" });
    await sleep(2000);
    const left = await page.evaluate(() => Array.from(document.querySelectorAll("a[href]"))
      .filter((a) => a.checkVisibility() && /[?&]station_id=1(&|$)|\/api\/stations\/1\//.test(a.getAttribute("href"))).map((a) => a.id));
    check("visible links of station Alpha with Beta chosen", left, []);
    check("transcript shown with Beta chosen", await transcript(page), []);
    check("summary shown with Beta chosen", await page.locator("#llm-summary-text").textContent(), "");
    for (const [button, language] of [["#llm-summarize", ""], ["#llm-translate", "hu"]]) {
      const target = page.locator(button);
      if (!(await target.isVisible()) || !(await target.isEnabled())) continue;
      if (language) await page.locator("#llm-transcript-lang").selectOption(language);
      await target.click();
      await sleep(500);
    }
    check("language model requests for station Alpha with Beta chosen", asked.filter(([, station]) => station === 1), []);
    await loadDay(page, "2026-01-01");
    await sleep(1000);
    check("summary button once a day of Beta is loaded", await page.locator("#llm-summarize").isEnabled(), true);
  },

  async translationToggle({ page }) {
    await loadDay(page, "2026-01-01");
    await page.locator("#transcript-pane").evaluate((pane) => { pane.open = true; });
    await page.getByText("Alpha spoken words").first().waitFor();
    const show = async (selector, language) => {
      await page.locator(selector).selectOption(language);
      await sleep(700);
    };
    await show("#llm-transcript-lang", "hu");
    check("Hungarian translation", await transcript(page), ["Alfa kimondott szavak"]);
    await show("#llm-summary-lang", "hu");
    check("translation after changing the summary language", await transcript(page), ["Alfa kimondott szavak"]);
    await show("#llm-transcript-lang", "");
    check("the original language after changing the summary language", await transcript(page), ["Alpha spoken words"]);
    await show("#llm-transcript-lang", "hu");
    await show("#llm-transcript-lang", "en");
    check("a language without a translation", await transcript(page), ["Alpha spoken words"]);
    check("status of a language without a translation", await page.locator("#llm-translation-status").textContent(),
      "No translation yet; use the button to translate the day's transcript.");
  },

  async archivedDays({ page }) {
    await view(page, "uploads");
    const row = page.locator("#daily-rows tr").first();
    await row.waitFor();
    check("recorded time of a complete day", await row.locator("td").nth(2).textContent(), "24:00:00");
    const label = (id) => row.locator(`a[href*='${id}']`).first().textContent();
    check("link of the notes", await label("f2"), "Notes");
    check("link of the summary", await label("f3"), "Summary");
    check("link of the translation", await label("f4"), "Translation (hu)");
  },

  async sourceSettings({ page, poll, get }) {
    const asked = [];
    page.removeAllListeners("dialog");
    let answer = true;
    page.on("dialog", (dialog) => { asked.push(dialog.message()); return answer ? dialog.accept() : dialog.dismiss(); });
    const stations = async () => (await get("/api/stations")).stations;
    const stored = async (name) => { const s = (await stations()).find((other) => other.name === name); return s && [s.mode, s.transcode_codec, s.bitrate, s.sound.rate_mode, s.sound.channels, s.sound.sample_rate, s.sound.effort, s.segment_minutes]; };
    const tab = (name) => page.locator("#source-tabs").getByRole("button", { name, exact: true }).click();
    const format = (name) => page.locator("#station-format").getByRole("radio", { name, exact: true }).check();
    const text = (id) => page.locator(id).textContent();
    const open = () => page.locator("#station-dialog").isVisible();
    const alpha = page.locator("#station-rows tr", { hasText: "Alpha" }).first();

    // Opening and closing without a change asks nothing.
    await fromMenu(alpha, "Edit");
    await format("Opus");
    await format("Original");
    await page.locator("#station-cancel").click();
    check("[open, questions] after closing without a change", [await open(), asked.length], [false, 0]);

    // A bit rate is typed; what the format cannot have is refused at once.
    await fromMenu(alpha, "Edit");
    await format("Opus");
    await page.locator("#station-bitrate").fill("73");
    check("space of Opus 73", await text("#station-estimate"), "About 33 MB an hour, 0.8 GB a day.");
    await page.locator("#station-channels").selectOption("mono");
    for (const [rate, want] of [["300", "Type a number from 16 to 256."], ["", "Type a number from 16 to 256."], ["0", "Type a number from 16 to 256."]]) {
      await page.locator("#station-bitrate").fill(rate);
      check(`mono Opus with "${rate}"`, await text("#station-estimate"), want);
      await page.locator("#station-save").click();
      check(`saving mono Opus with "${rate}"`, [await text("#station-message"), await open(), await stored("Alpha")], [want, true, ["bypass", "opus", "96k", "", "", 0, "", 5]]);
    }
    await page.locator("#station-bitrate").fill("73");
    await page.locator("#station-rate-mode").selectOption("cbr");
    await page.locator("#station-effort").selectOption("low");
    await page.locator("#segment-minutes").fill("30");

    // A second source has its own settings; the typed values of both stay
    // while the tabs change.
    await tab("Add source");
    await page.locator("#source-label").fill("MP3 128");
    await page.locator("#station-rate-mode").selectOption("vbr");
    await format("MP3");
    check("MP3 begins with its own bit rate type", await page.locator("#station-rate-mode").inputValue(), "cbr");
    await page.locator("#station-bitrate").fill("100");
    check("steps of MP3", await text("#station-estimate"), "About 43 MB an hour, 1.0 GB a day. MP3 has fixed steps, so 100 becomes 96.");
    await page.locator("#station-channels").selectOption("stereo");
    await page.locator("#station-sample-rate").selectOption("44100");
    await tab("Main stream");
    check("values of the first tab", [await page.locator("#station-bitrate").inputValue(), await page.locator("#station-channels").inputValue()], ["73", "mono"]);

    // The new source has no address yet: nothing is saved, and its tab opens.
    await page.locator("#station-save").click();
    await sleep(300);
    check("a source without an address", [await text("#station-message"), await text("#source-tabs [aria-current=true]"), await page.evaluate(() => document.activeElement.id)],
      ["Enter an http:// or https:// stream address.", "MP3 128", "station-url"]);
    check("nothing is saved by then", await stored("Alpha"), ["bypass", "opus", "96k", "", "", 0, "", 5]);
    // Closing asks before the input is lost.
    answer = false;
    await page.keyboard.press("Escape");
    await sleep(200);
    check("[open, question] after Escape", [await open(), asked], [true, ["Close without saving the changes?"]]);
    answer = true;
    await page.locator("#station-url").fill("https://invalid.example/mp3");
    await page.locator("#station-save").click();
    await page.locator("#station-dialog").waitFor({ state: "hidden" });
    check("main stream on the server", await stored("Alpha"), ["transcode", "opus", "73k", "cbr", "mono", 0, "low", 30]);
    check("second source on the server", await stored("Alpha (MP3 128)"), ["transcode", "mp3", "100k", "", "stereo", 44100, "low", 30]);
    check("message", await text("#notice"), "Station saved.");
    await poll();
    check("rows of the list", await page.locator("#station-rows .station-name").allTextContents(), ["Alpha", "MP3 128", "Beta"]);

    // The server refuses the second source (its folder name is taken): the
    // first one is saved, the refused one stays open with its input.
    await fromMenu(alpha, "Edit");
    await page.locator("#station-bitrate").fill("80");
    await tab("Add source");
    await page.locator("#source-label").fill("Copy");
    await page.locator("#source-slug").fill("beta");
    await page.locator("#station-url").fill("https://invalid.example/copy");
    await page.locator("#station-save").click();
    await sleep(700);
    check("a source that the server refuses", [await text("#station-message"), await open(), await page.locator("#source-slug").inputValue(), (await stored("Alpha"))[2]],
      ["A station or stream with this folder name already exists", true, "beta", "80k"]);
    await page.locator("#source-slug").fill("");
    await page.locator("#station-save").click();
    await page.locator("#station-dialog").waitFor({ state: "hidden" });
    check("the source after the correction", Boolean(await stored("Alpha (Copy)")), true);

    // A new station with its first recording in one step.
    await page.locator("#station-add").click();
    await page.locator("#station-name").fill("Rádió Új 1");
    check("identifier made from the name", await page.locator("#station-slug").inputValue(), "radio-uj-1");
    await page.locator("#station-url").fill("https://invalid.example/new");
    await format("AAC");
    await page.getByRole("button", { name: "Save and record", exact: true }).click();
    await page.locator("#station-dialog").waitFor({ state: "hidden" });
    check("new station", await stored("Rádió Új 1"), ["transcode", "aac", "96k", "", "", 0, "", 30]);
    await sleep(1200);
    await poll();
    // Saving leaves a recording alone; "use now" starts it again once.
    const count = async () => page.evaluate(async (p) => (await fetch(p)).json(), "/test/recorder");
    const before = await count();
    const row = page.locator("#station-rows tr", { hasText: "Rádió Új 1" });
    await fromMenu(row, "Edit");
    await page.locator("#station-bitrate").fill("111");
    await page.locator("#station-save").click();
    await page.locator("#station-dialog").waitFor({ state: "hidden" });
    check("message after Save while recording", await text("#notice"), "Station saved; the change takes effect at the next start.");
    check("stops after Save", (await count()).stops - before.stops, 0);
    await fromMenu(row, "Edit");
    await page.locator("#station-bitrate").fill("112");
    await page.getByRole("button", { name: "Save and use now", exact: true }).click();
    await page.locator("#station-dialog").waitFor({ state: "hidden" });
    check("[stops, message] after Save and use now", [(await count()).stops - before.stops, await text("#notice")], [1, "Saved. The recording starts again with the new settings."]);
  },

  async uploadStatus({ page, poll, get }) {
    const text = (id) => page.locator(id).textContent();
    const pages = async (names) => { const seen = []; for (const name of names) { await view(page, name); seen.push(await page.locator("#upload-status").isVisible()); } return seen; };
    check("the status is on every page", await pages(["stations", "listen", "uploads", "search", "setup"]), [true, true, true, true, true]);
    await view(page, "uploads");
    check("nothing is uploading", (await text("#upload-status")).startsWith("Nothing is uploading"), true);
    // Alpha's rule is saved but off, Beta's is on.
    const items = page.locator("#auto-uploads li");
    const item = (name) => items.filter({ hasText: name });
    check("badges", [await item("Alpha").locator(".badge").textContent(), await item("Beta").locator(".badge").textContent()], ["Off", "On"]);
    check("why nothing is sent", (await item("Alpha").textContent()).includes("The settings are saved, but nothing is sent until you switch it on."), true);
    await item("Alpha").getByRole("button", { name: "Switch on the automatic upload of Alpha" }).click();
    await sleep(700);
    const rule = (await get("/api/daily-archive")).rules.find((r) => r.station_id === 1);
    check("rule after switching it on", [rule.enabled, rule.upload, rule.item_prefix, rule.upload_clips, rule.first_day], [true, true, "alpha-radio", true, "2026-01-05"]);
    check("badge after switching it on", await item("Alpha").locator(".badge").textContent(), "On");

    // A chosen part: the server refuses a gap, takes the rest, and the status
    // follows the upload to its end.
    await loadDay(page, "2026-03-01");
    await page.locator("#part-upload").click();
    check("without a chosen part", (await text("#notice")).startsWith("Choose a part first"), true);
    const choose = (from, to) => page.evaluate(([a, b]) => { setInstantInput($("clip-start"), Date.parse(a)); setInstantInput($("clip-end"), Date.parse(b)); showClipOnTimeline(); }, [from, to]);
    await choose("2026-03-01T09:00:00Z", "2026-03-01T10:30:00Z");
    await page.locator("#part-upload").click();
    check("suggested item", await page.locator("#upload-item").inputValue(), "alpha-20260301-0900");
    await page.locator("#upload-send").click();
    check("without the rights confirmation the dialog stays", await page.locator("#upload-dialog").isVisible(), true);
    await page.locator("#upload-rights").check();
    await page.locator("#upload-send").click();
    await sleep(500);
    check("a part with a gap", [await page.locator("#upload-dialog").isVisible(), await text("#upload-message")], [true, "The selected time range is incomplete or has too many segments"]);
    await page.locator("#upload-cancel").click();
    await choose("2026-03-01T10:01:00Z", "2026-03-01T10:03:00Z");
    await page.locator("#part-upload").click();
    await page.locator("#upload-format").getByRole("radio", { name: "Opus", exact: true }).check();
    await page.locator("#upload-rights").check();
    await page.locator("#upload-send").click();
    await page.locator("#upload-dialog").waitFor({ state: "hidden" });
    await sleep(700);
    check("status after sending", [await text("#upload-status strong"), await page.evaluate(() => location.hash)], ["Preparing an upload", "#uploads"]);
    await page.request.get(`${url}/test/uploading`);
    await poll();
    check("status while it is sent", [await text("#upload-status strong"), await page.locator("#upload-now .progress").getAttribute("aria-valuenow")], ["Uploading now: 28%", "28"]);
    await page.request.get(`${url}/test/uploaded`);
    await page.waitForFunction(() => document.querySelector("#upload-status strong").textContent !== "Uploading now: 28%", null, { timeout: 15000 }).catch(() => {});
    await poll();
    check("status afterwards", (await text("#upload-status strong")).startsWith("Uploading"), false);
  },

  async viewerPages({ page, poll }) {
    const errors = [];
    page.on("pageerror", (error) => errors.push(error.message));
    const shown = async (selector) => page.locator(selector).isVisible();
    for (const name of ["stations", "listen", "uploads", "search"]) { await view(page, name); check(`page ${name}`, await page.locator(`.page[data-page=${name}] h2`).first().isVisible(), true); }
    check("message", await page.locator("#notice").textContent(), "");
    // The test's recorder has no load to show, so its message is not checked.
    await view(page, "setup");
    check("groups for users who are not administrators", await page.locator("#setup-tabs button").allTextContents(), ["Recording and server load", "Storage and limits", "Observed servers", "Login"]);
    check("settings are not shown", [await shown("#settings-section"), await shown("#settings-find")], [false, false]);
    check("parts of a group", await page.locator("#setup-parts").count(), 0);
    await page.setViewportSize({ width: 390, height: 844 });
    check("groups in the list of a phone", await page.locator("#setup-select option").evaluateAll((options) => options.filter((option) => !option.hidden).map((option) => option.textContent)), ["Recording and server load", "Storage and limits", "Observed servers", "Login"]);
    await page.setViewportSize({ width: 1280, height: 720 });
    await view(page, "stations");
    await page.locator("#station-rows details.menu > summary").first().click();
    check("Delete in the menu", await page.locator("#station-rows").getByRole("button", { name: "Delete", exact: true }).count(), 0);
    // Problems of a station can be read in its row, not only in its menu.
    // The list is not drawn again while a menu is open.
    await page.keyboard.press("Escape");
    const problems = ["Incomplete recordings need review; details in the server log", "stream unavailable"];
    await page.route("**/api/stations", async (route) => {
      const response = await route.fetch();
      const data = await response.json();
      data.stations[0] = { ...data.stations[0], recovery_error: problems[0], recorder_error: problems[1] };
      return route.fulfill({ response, json: data });
    });
    await poll();
    for (const problem of problems) check(`shown: ${problem}`, await page.locator("#station-rows").getByText(problem, { exact: true }).first().isVisible(), true);
    check("errors", errors, []);
  },

  // everyLanguage opens every page, settings group and tab of the station
  // panel in every language, on a computer and a phone. Nothing may be wider
  // than its place, and no text that has a translation may stay in English.
  // English itself is measured first: it shows what is the same in any
  // language.
  async everyLanguage({ page }) {
    const errors = [];
    page.on("pageerror", (error) => errors.push(error.message));
    await page.addInitScript(() => { const code = sessionStorage.getItem("test-language"); if (code) localStorage.setItem("oasa-language", code); });
    const problems = (code) => page.evaluate(async (lang) => {
      const found = [];
      const seen = (el) => el.getClientRects().length > 0 && getComputedStyle(el).visibility !== "hidden" && !el.closest(".visually-hidden");
      const name = (el) => `${el.tagName.toLowerCase()}${el.id ? "#" + el.id : ""} "${el.textContent.trim().replace(/\s+/g, " ").slice(0, 60)}"`;
      const scrolls = (el) => { for (let p = el; p && p !== document.body; p = p.parentElement) if (/auto|scroll/.test(getComputedStyle(p).overflowX)) return true; return false; };
      const root = document.documentElement;
      if (root.scrollWidth > root.clientWidth) found.push(`wide: the page is ${root.scrollWidth - root.clientWidth}px wider than the screen`);
      const top = document.querySelector("dialog[open]") || document.body;
      for (const el of top.querySelectorAll("button, summary, label, th, h2, h3, legend, .chips, #menu span")) {
        if (!seen(el)) continue;
        const box = el.getBoundingClientRect();
        if (!scrolls(el) && (box.right > root.clientWidth + 1 || box.left < -1)) found.push(`outside: ${name(el)}`);
        else if (el.scrollWidth > el.clientWidth + 1 && el.clientWidth > 0 && getComputedStyle(el).display !== "inline") found.push(`cut: ${name(el)}`);
      }
      for (const span of document.querySelectorAll("#menu span")) {
        if (seen(span) && span.getBoundingClientRect().width > span.parentElement.getBoundingClientRect().width) found.push(`menu: ${name(span)}`);
      }
      // On a phone the list of languages and Log out share the first row with the name.
      if (seen($("logout")) && $("logout").getBoundingClientRect().top > document.querySelector("#side h1").getBoundingClientRect().bottom) found.push(`second row: ${name($("logout"))}`);
      if (lang !== "en") {
        const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
        for (let node = walker.nextNode(); node; node = walker.nextNode()) {
          const text = node.nodeValue.trim();
          // Settings with fixed values list the values, and languages their own names.
          if (node.parentElement.tagName === "OPTION" && (node.parentElement.value === text || node.parentElement.closest("#setting-OASA_LANGUAGE"))) continue;
          if (text && dictionary[text] !== undefined && dictionary[text] !== text && !Object.values(dictionary).includes(text) && !node.parentElement.closest("[translate=no], script, style")) found.push(`English: "${text.slice(0, 60)}"`);
        }
      }
      return found;
    }, code);
    const codes = await page.locator("#language option").evaluateAll((options) => options.map((option) => option.value));
    const same = new Set();
    for (const code of codes) {
      await page.setViewportSize({ width: 1280, height: 720 });
      await page.evaluate((lang) => { showPage("stations"); sessionStorage.setItem("test-language", lang); }, code);
      await page.reload();
      await page.locator("#station-rows tr").first().waitFor();
      check(`${code}: language of the page`, await page.evaluate(() => document.documentElement.lang), code);
      const list = [];
      const look = async (place) => { for (const problem of await problems(code)) list.push(`${place}: ${problem}`); };
      for (const [size, width, height] of [["computer", 1280, 720], ["phone", 360, 740]]) {
        await page.setViewportSize({ width, height });
        for (const name of ["stations", "listen", "uploads", "search"]) { await view(page, name); await sleep(60); await look(`${size}, ${name}`); }
        await page.evaluate(() => showPage("setup"));
        for (const tab of await page.locator("#setup-tabs button").evaluateAll((buttons) => buttons.map((button) => button.dataset.tab))) {
          await page.evaluate((id) => showPage("setup", id), tab);
          await sleep(60);
          await look(`${size}, settings ${tab}`);
        }
        await view(page, "stations");
        await page.locator("#station-rows details.menu > summary").first().click();
        await look(`${size}, station menu`);
        await page.locator("#station-rows details.menu[open] button").first().click();
        await page.locator("#station-dialog").waitFor({ state: "visible" });
        for (const tab of await page.locator("#source-tabs button").all()) { await tab.click(); await sleep(60); await look(`${size}, station panel`); }
        if (process.env.OASA_BROWSER_SHOTS) await page.screenshot({ path: `${process.env.OASA_BROWSER_SHOTS}/${code}-${size}-panel.png` });
        await page.keyboard.press("Escape");
        await page.locator("#station-dialog").waitFor({ state: "hidden" });
        if (process.env.OASA_BROWSER_SHOTS) for (const name of ["stations", "listen", "uploads"]) { await view(page, name); await sleep(80); await page.screenshot({ path: `${process.env.OASA_BROWSER_SHOTS}/${code}-${size}-${name}.png` }); }
      }
      // The position without the text is compared with English.
      const kind = (problem) => problem.replace(/ ".*$/, "");
      if (code === "en") for (const problem of list) same.add(kind(problem));
      check(`${code}: problems`, [...new Set(list.filter((problem) => !same.has(kind(problem))))], []);
    }
    check("errors", errors, []);
  },

  async stationForm({ page, get }) {
    for (const name of ["Long", "Jingles"]) {
      const row = page.locator("#station-rows tr", { hasText: name });
      await fromMenu(row, "Edit");
      await page.locator("#source-tabs").getByRole("button", { name: "Station details" }).click();
      await page.locator("#station-description").fill("new text");
      await page.getByRole("button", { name: "Save station", exact: true }).click();
      await sleep(1000);
      const why = await page.evaluate(() => document.getElementById("station-message").textContent || document.getElementById("notice").textContent);
      const station = (await get("/api/stations")).stations.find((s) => s.name === name);
      check(`${name}: saved description (page says: ${why})`, station.description, "new text");
      check(`${name}: retention and patterns kept`, [station.retention_days, station.title_ignore || []],
        name === "Long" ? [1000, []] : [station.retention_days, ["(?i)jingle"]]);
      check(`${name}: the panel closes after saving`, await page.locator("#station-dialog").isVisible(), false);
    }
  },

  async applySettings({ page, get }) {
    await view(page, "setup", "recording");
    await page.locator("#setting-OASA_MAX_RECORDERS").fill("8");
    await page.locator("#settings-submit").click();
    await page.locator("#settings-pending").waitFor({ state: "visible" });
    const reloaded = page.waitForEvent("load");
    await page.locator("#settings-apply").click();
    await reloaded;
    await page.locator("#app").waitFor({ state: "visible" });
    await page.waitForLoadState("networkidle");
    await sleep(500);
    check("the page asks to apply again", await page.locator("#settings-pending").isVisible(), false);
    check("the running worker has changes waiting", (await get("/api/settings")).restart_pending, false);
  },

  async importNamesLockedSettings({ page }) {
    await view(page, "setup", "config", "config-details");
    const settings = { OASA_LISTEN: "127.0.0.1:9000", OASA_BACKEND_SECRET: "backend-secret-0123456789-0123456789" };
    await page.locator("#config-file").setInputFiles({ name: "config.json", mimeType: "application/json",
      buffer: Buffer.from(JSON.stringify({ oasa_config: 1, contains_secrets: true, settings, stations: [] })) });
    await page.locator("#config-preview").click();
    await page.locator("#config-diff li").first().waitFor();
    check("the preview", await page.locator("#config-diff li").allTextContents(), [
      "Setting OASA_BACKEND_SECRET is not imported, because it is locked to the environment on this server: •••",
      "Setting OASA_LISTEN is not imported, because it is locked to the environment on this server: 127.0.0.1:9000"]);
  },

  async partlyRecordedProgramme({ page }) {
    await clipProgramme(page);
    check("End is filled in", await page.locator("#clip-end").inputValue() !== "", true);
    await page.locator("#clip-form button").last().click();
    await sleep(1500);
    check("notice after sending the form", await page.locator("#notice").textContent(), "The clip has been queued for processing.");
  },

  async programmeWithGap({ page }) {
    await clipProgramme(page);
    check("End", (await page.locator("#clip-end").inputValue()).slice(0, 19).padEnd(19, ":00"), "2026-03-01T10:05:00");
  },

  async timelineDrag({ page }) {
    await loadDay(page, "2026-03-01");
    const bar = page.locator("#tl-bar");
    await bar.waitFor({ state: "visible" });
    await sleep(1000);
    await bar.scrollIntoViewIfNeeded();
    const box = await bar.boundingBox();
    const x = (part) => Math.round(box.x + box.width * part);
    const y = Math.round(box.y + box.height / 2);
    await page.mouse.move(x(0.35), y);
    await page.mouse.down();
    await page.mouse.move(x(0.65), y, { steps: 5 });
    await page.mouse.up();
    await sleep(500);
    check("Start is about 08:24", (await page.locator("#clip-start").inputValue()).slice(0, 12), "2026-03-01T0");
    check("End is about 15:36", (await page.locator("#clip-end").inputValue()).slice(0, 13), "2026-03-01T15");
  },

  async shareLinks({ page, poll, get }) {
    await view(page, "listen");
    const rows = page.locator("#share-rows tr");
    check("links made elsewhere", await rows.locator("td:first-child").allTextContents(), ["Day file: alpha-20260102.mp3"]);
    await page.locator("#clip-rows").getByRole("button", { name: "Share (3 h)" }).click();
    await page.locator("#share-result a").waitFor();
    await sleep(500);
    const clip = (await get("/api/shares")).shares.find((share) => share.kind === "clip");
    check("hours the clip's link works", (Date.parse(clip.expires_at) - Date.parse(clip.created_at)) / 3600000, 3);
    check("links after sharing a clip", (await rows.locator("td:first-child").allTextContents()).sort(), ["Clip: Shared clip", "Day file: alpha-20260102.mp3"]);
    await rows.filter({ hasText: "Shared clip" }).getByRole("button", { name: "Revoke" }).click();
    await sleep(500);
    check("links after revoking the clip's link", await rows.locator("td:first-child").allTextContents(), ["Day file: alpha-20260102.mp3"]);
    check("the revoked link is no longer shown", await page.locator("#share-result").textContent(), "");
    await rows.getByRole("button", { name: "Revoke" }).click();
    await sleep(500);
    check("links on the server", (await get("/api/shares")).shares, []);
    await poll();
    check("the empty list is shown", await page.locator("#share-links").isVisible(), false);
  },

  async clipChoice({ page }) {
    const sent = [];
    await page.route(/\/api\/exports\/[^/]+\/publish$/, (route) => {
      sent.push([new URL(route.request().url()).pathname, route.request().postDataJSON()]);
      return route.fulfill({ status: 202, json: { status: "pending" } });
    });
    const publishing = () => view(page, "uploads", "", "publish-details", "copies-details");
    const turn = async (button) => {
      await view(page, "listen");
      const loaded = page.waitForResponse("**/api/exports?page=*");
      await page.locator(button).click();
      await loaded;
      await sleep(300);
    };
    const state = async () => [await page.locator("#publish-clip").inputValue(), await page.locator("#send-clip").inputValue(), await page.locator("#publish-rights").isChecked()];
    await publishing();
    await page.locator("#publish-clip").selectOption("job-190");
    await page.locator("#send-clip").selectOption("job-180");
    await page.locator("#publish-item").fill("my-interview-item");
    await page.locator("#publish-title").fill("Interview of Clip190");
    await page.locator("#publish-rights").check();
    await turn("#clip-older");
    check("[publish, copy, rights] on the next page", await state(), ["job-190", "job-180", true]);
    check("a clip of the next page can be chosen", await page.locator("#publish-clip option[value=job-50]").count(), 1);
    await page.locator("#publish-form").evaluate((form) => form.requestSubmit());
    await sleep(500);
    check("published", sent.map(([path, body]) => [path, body.title]), [["/api/exports/job-190/publish", "Interview of Clip190"]]);
    // The chosen clip is deleted: no other one takes its place.
    await turn("#clip-newer");
    check("[publish, copy] back on the first page", (await state()).slice(0, 2), ["job-190", "job-180"]);
    await publishing();
    await page.locator("#publish-rights").check();
    await view(page, "listen");
    await page.locator("#clip-rows tr", { hasText: "Clip190" }).getByRole("button", { name: "Delete" }).click();
    await page.locator("#confirm-password").fill(password);
    const deleted = page.waitForResponse("**/api/exports/job-190/delete");
    await page.locator("#confirm-ok").click();
    check("status of the deletion", (await deleted).ok(), true);
    await sleep(700);
    check("[publish, copy, rights] after the chosen clip was deleted", await state(), ["", "job-180", false]);
    await turn("#clip-older");
    check("[publish, copy, rights] on the next page after that", await state(), ["", "job-180", false]);
    await publishing();
    await page.locator("#publish-rights").check();
    await page.locator("#publish-form").evaluate((form) => form.requestSubmit());
    await sleep(500);
    check("nothing is published without a choice", [sent.length, await page.locator("#notice").textContent()], [1, "Choose audio to publish."]);
  },

  async liveReload({ page }) {
    let loads = 0;
    let broken = false;
    await page.route("**/api/timeshift/timeline?*", (route) => { loads++; return broken ? route.abort() : route.continue(); });
    const minutes = async (n) => {
      loads = 0;
      for (let i = 0; i < n; i++) { await page.clock.runFor(61000); await sleep(500); }
      return loads;
    };
    const today = await page.evaluate(() => new Date().toISOString().slice(0, 10));
    await loadDay(page, today);
    await sleep(500);
    check("the running day reloads", (await minutes(2)) >= 1, true);
    await page.evaluate(() => {
      Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
      document.dispatchEvent(new Event("visibilitychange"));
    });
    check("reloads while the tab is hidden", await minutes(2), 0);
    await page.evaluate(() => { delete document.visibilityState; document.dispatchEvent(new Event("visibilitychange")); });
    check("reloads within 2 minutes of the tab being visible again", (await minutes(2)) >= 1, true);
    broken = true;
    check("a failing reload was tried", (await minutes(1)) >= 1, true);
    broken = false;
    check("reloads within 2 minutes of a failed reload", (await minutes(2)) >= 1, true);
  },

  async noticeInView({ page }) {
    await view(page, "listen");
    await page.locator("#station-select").selectOption("1");
    await view(page, "uploads", "", "daily-settings");
    await page.evaluate(() => {
      window.noticeTexts = [];
      new MutationObserver(() => window.noticeTexts.push(document.getElementById("notice").textContent))
        .observe(document.getElementById("notice"), { childList: true });
    });
    // shown is the text of the message line and whether it is on the screen,
    // in front of everything else.
    const shown = () => page.evaluate(() => {
      const line = document.getElementById("notice");
      const box = line.getBoundingClientRect();
      return [line.textContent, line === document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2)];
    });
    const press = async (selector, path) => {
      const answered = page.waitForResponse(path);
      await page.locator(selector).last().click();
      await answered;
      await sleep(700);
    };
    const saved = "Daily archive settings saved.";
    await press("#daily-form button", "**/api/daily-archive/rules");
    check("[message, in view] after saving the daily archive settings", await shown(), [saved, true]);
    await press("#daily-form button", "**/api/daily-archive/rules");
    check("messages after saving them twice", await page.evaluate(() => window.noticeTexts), [saved, "", saved]);
    await view(page, "listen");
    await page.locator("#clip-start").fill("2026-03-01T10:00:00");
    await page.locator("#clip-end").fill("2026-03-01T10:01:00");
    await press("#clip-form button", "**/api/exports/slice");
    check("[message, in view] after a refused clip", await shown(), ["The selected time range is incomplete or has too many segments", true]);
    const covered = await page.evaluate(() => {
      showPage("uploads");
      document.getElementById("daily-station").scrollIntoView({ block: "start" });
      return document.getElementById("notice").getBoundingClientRect().bottom > document.getElementById("daily-station").getBoundingClientRect().top;
    });
    check("the message covers a control that was scrolled to", covered, false);
  },

  async recordingStart({ page }) {
    await loadDay(page, "2026-03-01");
    const resolved = async (act) => {
      const answered = page.waitForResponse("**/api/timeshift/resolve?*");
      await act();
      const response = await answered;
      return [response.status(), (await response.json()).offset_seconds < 0.01];
    };
    await page.locator("#segments-details").evaluate((details) => { details.open = true; });
    const row = page.locator("#segment-rows tr").filter({ has: page.locator("details.menu") }).first();
    await page.locator("#play-details").evaluate((details) => { details.open = true; });
    await row.getByRole("button", { name: "Play", exact: true }).click();
    check("Play of the segment", await resolved(() => page.locator("#play").click()), [200, true]);
    await fromMenu(row, "Start");
    await fromMenu(row, "End");
    await page.locator("#clip-form button").last().click();
    await sleep(1000);
    check("clip of the segment", (await page.locator("#clip-rows tr").count()), 1);

    const bar = page.locator("#tl-bar");
    await bar.scrollIntoViewIfNeeded();
    const box = await bar.boundingBox();
    const x = (hours) => box.x + (box.width * hours) / 24;
    const y = box.y + 14;
    check("a click in the gap before the recording", await resolved(() => page.mouse.click(x(5), y)), [200, true]);
    // Both edges of a new selection snap to the recording, which lasts from
    // 10:00:20.123456789 to 13:00:40.987654321.
    await page.locator("#tl-clear").click();
    await page.mouse.move(x(10) + 3, y);
    await page.mouse.down();
    await page.mouse.move(x(13) - 2, y, { steps: 5 });
    await page.mouse.up();
    await sleep(500);
    const times = {};
    for (const id of ["clip-start", "clip-end", "transcript-start", "transcript-end"]) times[id] = (await page.locator(`#${id}`).inputValue()).slice(11);
    check("times of the snapped selection", times,
      { "clip-start": "10:00:20.124", "clip-end": "13:00:40.987", "transcript-start": "10:00:21", "transcript-end": "13:00:40" });
  },

  async pendingResults({ page, poll }) {
    await view(page, "listen");
    await page.locator("#station-select").selectOption("1");
    await loadDay(page, "2026-01-01");
    await page.locator("#transcript-pane").evaluate((pane) => { pane.open = true; });
    await page.getByText("Alpha spoken words").first().waitFor();
    const text = (id) => page.locator(id).textContent();
    await page.locator("#llm-summary-lang").selectOption("en");
    await page.locator("#llm-transcript-lang").selectOption("en");
    await sleep(500);
    await page.locator("#llm-summarize").click();
    await page.locator("#llm-translate").click();
    await sleep(700);
    check("states after the requests", [await text("#llm-summary-status"), await text("#llm-translation-status")], ["Summary queued.", "Translation queued."]);
    await page.locator("#transcript-pane-lines button").first().focus();
    await poll();
    check("the poll keeps the focus on a line", await page.evaluate(() => Boolean(document.activeElement.closest("#transcript-pane-lines"))), true);
    await page.request.get(`${url}/test/run-llm-jobs`);
    await poll();
    check("state of the finished summary", await text("#llm-summary-status"), "Machine-generated by local server (text stays on your network) (fake-1).");
    check("the finished summary is shown", (await text("#llm-summary-text")).includes("morning news"), true);
    check("the finished translation is shown", await transcript(page), ["EN Alpha spoken words"]);
    await page.locator("#llm-transcript-lang").selectOption("hu");
    await page.locator("#llm-translate").click();
    await sleep(500);
    await page.request.get(`${url}/test/fail-llm-jobs`);
    await poll();
    check("state of a failed translation", await text("#llm-translation-status"), "The translation failed: The provider did not answer");
  },

  async automaticResults({ page, poll }) {
    const language = page.locator("#llm-summary-lang");
    const choose = async (station) => {
      await view(page, "listen");
      await page.locator("#station-select").selectOption(station);
      await sleep(700);
      return language.inputValue();
    };
    check("summary language of a station without its own", await choose("1"), "hu");
    check("summary language of a station with its own", await choose("2"), "de");
    check("summary language after going back", await choose("1"), "hu");
    await loadDay(page, "2026-01-01");
    await page.locator("#transcript-pane").evaluate((pane) => { pane.open = true; });
    await page.getByText("Alpha spoken words").first().waitFor();
    await page.locator("#llm-transcript-lang").selectOption("en");
    await sleep(700);
    check("automatic translation", await transcript(page), ["Automatic English words"]);
    check("its state", await page.locator("#llm-translation-status").textContent(), "Machine translation of the transcripts translated so far; times are kept.");
    check("its downloads", await page.locator("#llm-translation-downloads").isVisible(), false);
    // A failed translation of the whole day is reported beside them.
    await page.locator("#llm-translate").click();
    await sleep(700);
    check("state after asking for the whole day", await page.locator("#llm-translation-status").textContent(), "Translation queued.");
    await page.request.get(`${url}/test/fail-llm-jobs`);
    await poll();
    check("state of the failed translation", await page.locator("#llm-translation-status").textContent(), "The translation failed: The provider did not answer");
    check("automatic translation after the failure", await transcript(page), ["Automatic English words"]);
    await language.selectOption("en");
    await poll();
    check("a chosen summary language after one poll", await language.inputValue(), "en");
  },

  async lateLanguageModelStatus({ page }) {
    let answer;
    const held = new Promise((resolve) => { answer = resolve; });
    await page.route("**/api/llm/status", async (route) => { await held; return route.continue(); });
    await page.reload();
    await page.locator("#station-select option", { hasText: "Alpha" }).waitFor({ state: "attached" });
    await view(page, "listen");
    await page.locator("#station-select").selectOption("1");
    await loadDay(page, "2026-01-01");
    await page.locator("#transcript-pane").evaluate((pane) => { pane.open = true; });
    await page.getByText("Alpha spoken words").first().waitFor();
    answer();
    await page.locator("#llm-pane").waitFor({ state: "visible" });
    await sleep(1000);
    check("summary button of the loaded day", await page.locator("#llm-summarize").isEnabled(), true);
    check("translation button of the loaded day", await page.locator("#llm-translate").isEnabled(), true);
    check("summary of the loaded day", await page.locator("#llm-summary-text").textContent(), "Stored summary");
  },

  // formDefaults looks at what the forms start with; expected is what the
  // server has.
  async formDefaults({ page, poll, get }) {
    const languages = async (id) => page.locator(`#${id} option`).allTextContents();
    const custom = (await get("/api/stations")).defaults.segment_minutes !== 30;
    await poll(); // the rule is read once a station is chosen
    await view(page, "stations");
    await page.locator("#station-add").click();
    check("segment length and retention of a new station", [await page.locator("#segment-minutes").inputValue(), await page.locator("#retention-days").inputValue()],
      custom ? ["5", "365"] : ["30", "30"]);
    await page.evaluate(() => $("station-dialog").close());
    await page.evaluate(() => openStationPanel(1));
    check("an existing station", [await page.locator("#segment-minutes").inputValue(), await page.locator("#retention-days").inputValue()], ["20", "40"]);
    await page.evaluate(() => $("station-dialog").close());
    check("clip format", await page.locator("#clip-format").inputValue(), custom ? "opus" : "mp3");
    check("bit rate of the clip", await page.locator("#clip-bitrate").inputValue(), custom ? "96k" : "192k");
    const names = custom ? ["Automatic", "Polish", "Hungarian"] : ["Automatic", "Hungarian", "English", "German"];
    check("languages of a request", await languages("transcript-language"), names);
    // The rule of Alpha has a language that is not offered any more.
    check("languages of the rule", await languages("auto-language"), custom ? [...names, "German"] : names);
    check("language of the rule", await page.locator("#auto-language").inputValue(), "de");
    await view(page, "listen", "", "auto-transcription");
    await page.locator("#transcript-language").selectOption("hu");
    await page.locator("#clip-format").selectOption("flac");
    await poll();
    check("chosen values after a refresh", [await page.locator("#transcript-language").inputValue(), await page.locator("#clip-format").inputValue()], ["hu", "flac"]);
    const sent = page.waitForRequest("**/api/transcription/auto");
    await page.locator("#auto-form button").click();
    check("language sent with the unchanged rule", (await sent).postDataJSON().language, "de");
  },
};

// clipProgramme presses "Create clip" of the programme "Morning show".
async function clipProgramme(page) {
  await loadDay(page, "2026-03-01");
  await page.locator("#programmes-details").evaluate((details) => { details.open = true; });
  await page.locator("#programme-rows tr", { hasText: "Morning show" }).getByRole("button", { name: "Create clip" }).click();
  await page.waitForFunction(() => document.getElementById("clip-start").value !== "");
  await sleep(500);
}

const asked = [];

// prepare answers the language model requests of the checks that need them.
async function prepare(page) {
  if (!["unsavedInput", "stationSwitch", "translationToggle"].includes(chosen)) return;
  await page.route("**/api/llm/status", (route) => route.fulfill({ json: llmStatus }));
  await page.route("**/api/llm/results?*", async (route) => {
    const query = new URL(route.request().url()).searchParams;
    const results = [];
    if (query.get("kind") === "summary" && query.get("station_id") === "1") {
      results.push({ id: 1, text: "Alpha summary", provider: "local", model: "test" });
    } else if (query.get("kind") === "translation" && query.get("lang") === "hu") {
      results.push({ id: 2, provider: "local", model: "test",
        segments: [{ start: "2026-01-01T00:00:00Z", end: "2026-01-01T00:00:02Z", text: "Alfa kimondott szavak" }] });
      if (chosen === "stationSwitch") await sleep(700);
    }
    return route.fulfill({ json: { results, jobs: [] } });
  });
  for (const action of ["summarize", "translate"]) {
    await page.route(`**/api/llm/${action}`, (route) => {
      asked.push([action, route.request().postDataJSON().station_id]);
      return route.fulfill({ json: { status: "pending" } });
    });
  }
}

(async () => {
  const browser = await playwright.chromium.launch({ executablePath: process.env.PLAYWRIGHT_EXECUTABLE_PATH || "/usr/bin/brave", headless: true });
  try {
    const page = await browser.newPage({ viewport: { width: 1280, height: 720 } });
    page.setDefaultTimeout(30000);
    await page.route("**/*", (route) => (new URL(route.request().url()).origin === new URL(url).origin ? route.continue() : route.abort()));
    page.on("dialog", (dialog) => dialog.accept());
    failOnPageErrors(page);
    await page.addInitScript(() => localStorage.setItem("oasa-language", "en"));
    await page.clock.install();
    await prepare(page);
    await page.goto(url);
    await page.locator("#identifier").fill(chosen === "viewerPages" ? "VIEWER-IDENTITY1" : "TEST-IDENTITY-01");
    await page.locator("#password").fill(password);
    const refreshed = async (start) => {
      const loaded = page.waitForResponse("**/api/uploads/overview");
      await start();
      await loaded;
      await sleep(700);
    };
    await refreshed(() => page.locator("#login-form button").click());
    await checks[chosen]({ page,
      // A refresh that is still running would end with older answers.
      poll: async () => {
        await page.waitForFunction(() => !polling);
        await refreshed(() => page.clock.runFor(10500));
      },
      get: (path) => page.evaluate(async (p) => (await fetch(p)).json(), path) });
  } finally {
    await browser.close();
  }
  if (failed) process.exitCode = 1;
})().catch((error) => { console.log(error.stack); process.exitCode = 2; });
