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

// A configured language model; summaries and translations are answered by
// the check itself.
const llmStatus = { targets: ["en", "hu"], queue: {}, providers: [{ name: "local", model: "test", configured: true, listed: true }] };

// loadDay shows a UTC day of the station chosen in the Archive section.
async function loadDay(page, day) {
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
      if (!(await page.locator("#current-password").isVisible())) await page.locator("summary", { hasText: "Change login details" }).click();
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
    const focused = () => page.evaluate(() => [document.activeElement.textContent, (document.activeElement.closest("tr") || document.body).cells?.[0].textContent]);
    const row = (name) => page.locator("#station-rows tr", { hasText: name });
    const toggle = row("Alpha").getByRole("button").first();
    check("button before", await toggle.textContent(), "Start recording");
    await toggle.click();
    await sleep(1000);
    await poll();
    check("station records on the server", (await get("/api/stations")).stations.find((s) => s.name === "Alpha").is_running, true);
    check("button after starting and one poll", await toggle.textContent(), "Stop recording");
    check("focus after starting and one poll", await focused(), ["Stop recording", "Alpha"]);

    // The list must not lose a chosen profile, and must keep the focus in
    // its row when another row appears above it.
    await row("Beta").locator("select").selectOption("music-96");
    await row("Beta").getByRole("button", { name: "Save profile" }).focus();
    await page.evaluate(() => request("/api/stations", "POST", { name: "Aardvark", slug: "aardvark", description: "",
      stream_url: "https://invalid.example/c", mode: "bypass", transcode_codec: "mp3", bitrate: "128k", segment_minutes: 5, retention_days: 30 }));
    await poll();
    check("first row after another station was added", await page.locator("#station-rows tr").first().locator("td").first().textContent(), "Aardvark");
    check("focus after another station was added", await focused(), ["Save profile", "Beta"]);
    check("chosen profile after one poll", await row("Beta").locator("select").inputValue(), "music-96");

    await page.locator("#settings-details > summary").click();
    const setting = page.locator(".setting", { has: page.locator("#setting-OASA_MAX_RECORDERS") });
    check("setting before", [await setting.locator("input").inputValue(), await setting.locator(".source").textContent()], ["7", "saved here"]);
    await setting.getByRole("button", { name: "Use default" }).click();
    await sleep(1000);
    const stored = (await get("/api/settings")).settings.find((item) => item.key === "OASA_MAX_RECORDERS");
    check("setting on the server", stored.source, "default");
    check("setting after Use default", [await setting.locator("input").inputValue(), await setting.locator(".source").textContent()], [stored.value, "default"]);
  },

  async unsavedInput({ page, poll }) {
    await page.evaluate(() => { for (const details of document.querySelectorAll("details")) details.open = true; });
    await poll();
    const forms = [["daily archive", "#daily-enabled"], ["storage caps", "#usage-storage-cap"],
      ["automatic transcription", "#auto-titles"], ["automatic summaries", "#llm-auto-summarize"]];
    for (const [name, selector] of forms) {
      const input = page.locator(selector);
      const box = (await input.getAttribute("type")) === "checkbox";
      const value = () => (box ? input.isChecked() : input.inputValue());
      if (box) await input.check(); else await input.fill("50GiB");
      await page.evaluate(() => document.activeElement.blur());
      await poll();
      check(`${name}: unsaved input after one poll`, await value(), box ? true : "50GiB");
    }
    // Choosing another station shows that station's stored settings.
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
    await page.locator("#usage-edit > summary").click();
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
    await page.locator("#settings-details > summary").click();
    await opened;
    await sleep(300);
    const recorders = page.locator("#setting-OASA_MAX_RECORDERS");
    const address = page.locator("#setting-OASA_PUBLIC_URL");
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
      await page.locator("#settings-form button", { hasText: "Save settings" }).click();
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
    await save(async () => {
      await recorders.fill("9");
      await address.fill("https://typed.example");
    });
    check("settings on the server after the first save", await stored(), ["8", ""]);
    check("settings typed while saving", [await recorders.inputValue(), await address.inputValue()], ["9", "https://typed.example"]);
    await page.locator("#settings-password").fill(password);
    await save(async () => {});
    check("settings on the server after the second save", await stored(), ["9", "https://typed.example"]);
    check("settings shown after the second save", [await recorders.inputValue(), await address.inputValue()], ["9", "https://typed.example"]);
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
    const row = page.locator("#daily-rows tr").first();
    await row.waitFor();
    check("recorded time of a complete day", await row.locator("td").nth(2).textContent(), "24:00:00");
    const label = (id) => row.locator(`a[href*='${id}']`).first().textContent();
    check("link of the notes", await label("f2"), "Notes");
    check("link of the summary", await label("f3"), "Summary");
    check("link of the translation", await label("f4"), "Translation (hu)");
  },

  async stationForm({ page, get }) {
    for (const name of ["Long", "Jingles"]) {
      const row = page.locator("#station-rows tr", { hasText: name });
      await row.getByRole("button", { name: "Edit", exact: true }).click();
      await page.locator("#station-description").fill("new text");
      await page.getByRole("button", { name: "Save station", exact: true }).click();
      await sleep(1000);
      const why = await page.evaluate(() => document.getElementById("retention-days").validationMessage || document.getElementById("notice").textContent);
      const station = (await get("/api/stations")).stations.find((s) => s.name === name);
      check(`${name}: saved description (page says: ${why})`, station.description, "new text");
      check(`${name}: retention and patterns kept`, [station.retention_days, station.title_ignore || []],
        name === "Long" ? [1000, []] : [station.retention_days, ["(?i)jingle"]]);
      if (await page.locator("#station-cancel").isVisible()) await page.locator("#station-cancel").click();
    }
  },

  async applySettings({ page, get }) {
    await page.locator("#settings-details > summary").click();
    await page.locator("#setting-OASA_MAX_RECORDERS").fill("8");
    await page.locator("#settings-form button", { hasText: "Save settings" }).click();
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
    const rows = page.locator("#share-rows tr");
    check("links made elsewhere", await rows.locator("td:first-child").allTextContents(), ["Day file: alpha-20260102.mp3"]);
    await page.locator("#clip-rows").getByRole("button", { name: "Share (24 hours)" }).click();
    await page.locator("#share-result a").waitFor();
    await sleep(500);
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
    const turn = async (button) => {
      const loaded = page.waitForResponse("**/api/exports?page=*");
      await page.locator(button).click();
      await loaded;
      await sleep(300);
    };
    const state = async () => [await page.locator("#publish-clip").inputValue(), await page.locator("#send-clip").inputValue(), await page.locator("#publish-rights").isChecked()];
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
    await page.locator("#publish-rights").check();
    await page.locator("#clip-rows tr", { hasText: "Clip190" }).getByRole("button", { name: "Delete" }).click();
    await page.locator("#confirm-password").fill(password);
    const deleted = page.waitForResponse("**/api/exports/job-190/delete");
    await page.locator("#confirm-ok").click();
    check("status of the deletion", (await deleted).ok(), true);
    await sleep(700);
    check("[publish, copy, rights] after the chosen clip was deleted", await state(), ["", "job-180", false]);
    await turn("#clip-older");
    check("[publish, copy, rights] on the next page after that", await state(), ["", "job-180", false]);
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
    await page.locator("#station-select").selectOption("1");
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
    await page.locator("#clip-start").fill("2026-03-01T10:00:00");
    await page.locator("#clip-end").fill("2026-03-01T10:01:00");
    await press("#clip-form button", "**/api/exports/slice");
    check("[message, in view] after a refused clip", await shown(), ["The selected time range is incomplete or has too many segments", true]);
    const covered = await page.evaluate(() => {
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
    const row = page.locator("#segment-rows tr").filter({ has: page.getByRole("button", { name: "Start", exact: true }) }).first();
    await row.getByRole("button", { name: "Play", exact: true }).click();
    check("Play of the segment", await resolved(() => page.locator("#play").click()), [200, true]);
    await row.getByRole("button", { name: "Start", exact: true }).click();
    await row.getByRole("button", { name: "End", exact: true }).click();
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
};

// clipProgramme presses "Create clip" of the programme "Morning show".
async function clipProgramme(page) {
  await loadDay(page, "2026-03-01");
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
    await page.addInitScript(() => localStorage.setItem("oasa-language", "en"));
    await page.clock.install();
    await prepare(page);
    await page.goto(url);
    await page.locator("#identifier").fill("TEST-IDENTITY-01");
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
