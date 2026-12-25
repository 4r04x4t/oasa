"use strict";
const { execSync, execFileSync } = require("node:child_process");
const { createRequire } = require("node:module");
let playwright;
try {
  const requireGlobal = createRequire(execSync("npm root -g", { stdio: ["ignore", "pipe", "ignore"] }).toString().trim() + "/index.js");
  try { playwright = requireGlobal("playwright"); } catch { playwright = requireGlobal("playwright-core"); }
} catch {
  const packages = JSON.parse(execFileSync("pnpm", ["list", "-g", "--json", "--depth", "0"]).toString());
  const dependency = packages[0].dependencies.playwright || packages[0].dependencies["playwright-core"];
  playwright = require(dependency.path);
}

(async () => {
  const origin = new URL(process.argv[2]).origin;
  const language = process.argv[3] || "en";
  const response = await fetch(`${origin}/assets/i18n/hu.json`);
  if (!response.ok) throw new Error(`dictionary: HTTP ${response.status}`);
  const dictionary = await response.json();
  const t = (text) => {
    if (language === "en") return text;
    if (!(text in dictionary)) throw new Error(`missing translation: ${text}`);
    return dictionary[text];
  };
  if (!process.env.OASA_BROWSER_PASSWORD) throw new Error("missing fixture password");
  const browser = await playwright.chromium.launch({
    executablePath: process.env.PLAYWRIGHT_EXECUTABLE_PATH || "/usr/bin/brave",
    headless: true,
    args: ["--autoplay-policy=no-user-gesture-required"],
  });
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(10000);
    const errors = [];
    await page.route("**/*", async (route) => {
      if (new URL(route.request().url()).origin === origin) return route.continue();
      errors.push(`non-fixture request: ${route.request().url()}`);
      await route.abort();
    });
    await page.addInitScript((lang) => localStorage.setItem("oasa-language", lang), language);
    page.on("pageerror", (error) => errors.push(error.message));
    page.on("console", (message) => { if (message.text().includes("Content Security Policy")) errors.push(message.text()); });
    await page.goto(process.argv[2]);
    await page.getByLabel(t("Identifier"), { exact: true }).fill("TEST-IDENTITY-01");
    await page.getByLabel(t("Password"), { exact: true }).fill(process.env.OASA_BROWSER_PASSWORD);
    await page.getByRole("button", { name: t("Log in"), exact: true }).click();
    await page.getByText("Local test", { exact: true }).first().waitFor();
    // The menu, a group of the settings, a tab of the station panel.
    const view = async (name, tab) => {
      const labels = { stations: "Stations", listen: "Listen", uploads: "Uploads", search: "Search", setup: "Settings" };
      await page.locator("#menu").getByRole("button", { name: t(labels[name]), exact: true }).click();
      if (tab) await page.locator("#setup-tabs").getByRole("button", { name: t(tab), exact: true }).click();
    };
    const edit = async (tab) => {
      await view("stations");
      const row = page.locator("#station-rows tr:has(details.menu)").first();
      await row.locator("details.menu > summary").click();
      await row.getByRole("button", { name: t("Edit"), exact: true }).click();
      if (tab) await page.locator("#source-tabs").getByRole("button", { name: t(tab), exact: true }).click();
    };
    const saved = () => page.locator("#station-dialog").waitFor({ state: "hidden" });
    if (await page.locator("html").getAttribute("lang") !== language) throw new Error("wrong language");
    await page.route("**/api/retention", (route) => route.fulfill({ json: {
      delete_enabled: true, deleted_files: 2, freed_bytes: 20, unverified_pending: 3, unverified_remote_pending: 4,
      stations: [{ name: "Local test", enabled: true, keep_days: 30, candidates: 0, protected: 0,
        awaiting_copy: 5, awaiting_copy_bytes: 100, missing_files: 0, skipped: 0 }],
    } }));
    await view("setup", "Storage and limits");
    const mode = page.locator("#retention-mode");
    await page.waitForFunction((text) => document.querySelector("#retention-mode").textContent.includes(text),
      t("Retention can remove older local segments hourly only after verifying an offloaded copy. The remote copy and index remain."));
    const modeText = await mode.textContent();
    for (const text of [
      t("Historical whole-file deletions: {files} files, {bytes} freed.").replace("{files}", "2"),
      t("Warning: {n} older interrupted deletions lack copy evidence. They are preserved for operator inspection; see the retention guide.").replace("{n}", "3"),
      t("Warning: {n} older automatic remote deletions are held for operator inspection; see the retention guide.").replace("{n}", "4"),
    ]) {
      if (!modeText.includes(text.split("{bytes}")[0])) throw new Error(`missing retention warning: ${text}`);
    }
    const awaiting = t("{n} segments, {bytes} awaiting verified offload").replace("{n}", "5");
    if (!(await page.locator("#retention-rows").textContent()).includes(awaiting.split("{bytes}")[0])) throw new Error("missing awaiting-copy count");
    const dailyHelp = t("Requires OASA_RETENTION_DELETE=true, complete verified daily coverage and a fresh offload readback. Unproven sources stay local; remote copies and indexes remain.");
    if ((await page.locator("#daily-delete-recordings-help").textContent()) !== dailyHelp) throw new Error("incorrect daily source-deletion warning");
    if ((await page.locator("#usage-storage-action option[value='delete-oldest']").textContent()) !== t("Remove oldest verified local copies")) throw new Error("incorrect storage-cap action");
    const protectedPreview = await page.evaluate(() => describePreview({
      candidates: 0, candidate_bytes: 0, protected: 1, protected_by: { published: 1 },
    }, "delete"));
    const copyLabel = language === "hu" ? "feltöltések/másolatok: 1" : "uploads/copies: 1";
    if (!protectedPreview.includes(copyLabel)) throw new Error(`copy protection preview: ${protectedPreview}`);
    const deleteRequests = [];
    await page.route("**/api/destination-uploads/du-preview/delete-remote", async (route) => {
      deleteRequests.push(route.request().postDataJSON());
      if (deleteRequests.length === 1) {
        return route.fulfill({ status: 409, json: { detail: "No other matching copy could be confirmed", last_copy: true } });
      }
      return route.fulfill({ status: 202, json: { status: "deleting" } });
    });
    const prompts = await page.evaluate(async () => {
      const original = window.confirmDestructive;
      const seen = [];
      window.confirmDestructive = async (options) => {
        seen.push(options.extra);
        return { password: "fixture", extra: true };
      };
      try {
        await deleteRemoteCopy({ id: "du-preview", target: "fixture", destination: "s3" });
        return seen;
      } finally {
        window.confirmDestructive = original;
      }
    });
    const confirmCopy = t("No other matching copy could be confirmed; delete it anyway");
    if (prompts.length !== 2 || prompts[1] !== confirmCopy || deleteRequests.length !== 2 ||
        deleteRequests[0].last_copy_confirmed || !deleteRequests[1].last_copy_confirmed) {
      throw new Error("ambiguous-copy confirmation did not round-trip");
    }
    await view("setup", "Recording and server load");
    await page.locator("#setting-OASA_MAX_RECORDERS").fill("4");
    await page.getByRole("button", { name: t("Save settings"), exact: true }).click();
    await page.getByText(t("Settings saved. Apply them to take effect."), { exact: true }).waitFor();
    await page.reload();
    // The address names the page and the group.
    await page.locator("#setting-OASA_MAX_RECORDERS").waitFor();
    if (await page.locator("#setting-OASA_MAX_RECORDERS").inputValue() !== "4") throw new Error("setting not persisted");
    await edit("Station details");
    await page.locator("#station-name").fill("Local edited");
    await page.getByRole("button", { name: t("Save station"), exact: true }).click();
    await page.getByText("Local edited", { exact: true }).first().waitFor();
    // The format chosen in the station form is the one that is saved.
    const savedFormat = () => page.evaluate(async () => {
      const station = (await (await fetch("/api/stations")).json()).stations.find((item) => item.id === 1);
      return [station.mode, station.transcode_codec, station.bitrate].join(" ");
    });
    for (const [label, bitrate, want] of [["FLAC", null, "transcode flac 96k"], ["Opus", "73", "transcode opus 73k"],
      ["MP3", "128", "transcode mp3 128k"], ["Original", null, "bypass mp3 128k"]]) {
      await edit();
      const name = language === "en" ? label : dictionary[label] || label; // Opus and MP3 stay as they are
      await page.getByRole("radiogroup", { name: t("Save recordings as") }).getByRole("radio", { name, exact: true }).check();
      if (await page.locator("#station-bitrate").isVisible() !== Boolean(bitrate)) throw new Error(`${label}: bit rate field`);
      const flacNote = t("FLAC of a lossy stream is several times larger than the original and adds no quality.");
      if ((await page.locator("#station-estimate").textContent() === flacNote) !== (label === "FLAC")) throw new Error(`${label}: note: ${await page.locator("#station-estimate").textContent()}`);
      if (bitrate) await page.locator("#station-bitrate").fill(bitrate);
      const answered = page.waitForResponse("**/api/stations/1/settings");
      await page.getByRole("button", { name: t("Save station"), exact: true }).click();
      if ((await answered).status() !== 200) throw new Error(`${label}: not saved`);
      if (await savedFormat() !== want) throw new Error(`${label}: saved as ${await savedFormat()}`);
      await saved();
      await edit();
      const shown = await page.locator("#station-format input:checked + span").textContent();
      if (shown !== name) throw new Error(`${label}: shown again as ${shown}`);
      await page.locator("#station-cancel").click();
      await saved();
    }
    await view("listen");
    await page.locator("#play-details > summary").click();
    await page.getByLabel(t("Day (UTC)"), { exact: true }).fill("2026-01-01");
    await page.getByRole("button", { name: t("Load timeline"), exact: true }).click();
    await page.getByText("First", { exact: true }).waitFor();
    await page.getByText("Second", { exact: true }).waitFor();
    await page.getByLabel(t("Playback start"), { exact: true }).fill("2026-01-01T00:00:00.500");
    await page.getByRole("button", { name: t("Play back"), exact: true }).click();
    await page.waitForFunction(() => document.getElementById("playing-track").textContent.includes("First"), null, { timeout: 5000 });
    await page.waitForFunction(() => document.getElementById("audio").currentSrc.endsWith("/api/timeshift/segment/2"), null, { timeout: 8000 });
    await page.waitForFunction(() => document.getElementById("playing-track").textContent.includes("Second"), null, { timeout: 5000 });
    // Visual timeline: gap and salvaged markers, zoom, click to play, drag
    // and keyboard selection.
    await page.locator("#tl").waitFor();
    if (await page.locator("#tl-svg .tl-gap").count() < 1) throw new Error("no gap drawn");
    if (await page.locator("#tl-svg .tl-band.salvaged").count() !== 1) throw new Error("no salvaged band drawn");
    // times presses Start or End in the menu of a listed file or title.
    const times = async (row, name) => {
      await row.locator("details.menu > summary").click();
      await row.locator("details.menu").getByRole("button", { name: t(name), exact: true }).click();
    };
    const bar = page.locator("#tl-bar");
    await bar.focus();
    await page.keyboard.press("Home");
    for (let i = 0; i < 5; i++) await page.keyboard.press(i % 2 ? "=" : "NumpadAdd");
    if (!await page.locator("#tl-overview").isVisible()) throw new Error("overview hidden when zoomed in");
    const box = await bar.boundingBox();
    const viewMs = 5 * 60 * 1000;
    const xAt = (ms) => box.x + (box.width * ms) / viewMs;
    const y = box.y + 14;
    await page.mouse.click(xAt(1000), y);
    await page.waitForFunction(() => document.getElementById("audio").currentSrc.endsWith("/api/timeshift/segment/1"), null, { timeout: 8000 });
    await page.waitForFunction(() => document.getElementById("playing-track").textContent.includes("First"), null, { timeout: 5000 });
    const headX = async () => Number(await page.locator("#tl-svg .tl-playhead").getAttribute("x1"));
    const firstX = await headX();
    await page.waitForFunction((x) => Number(document.querySelector("#tl-svg .tl-playhead").getAttribute("x1")) !== x, firstX, { timeout: 3000 });
    const msTolerance = viewMs / box.width + 1;
    const instant = async (id) => Date.parse(await page.locator(id).inputValue() + "Z");
    await page.keyboard.down("Shift");
    await page.mouse.move(xAt(500), y);
    await page.mouse.down();
    await page.mouse.move(xAt(3500), y, { steps: 8 });
    await page.mouse.up();
    await page.keyboard.up("Shift");
    const base = Date.parse("2026-01-01T00:00:00Z");
    if (Math.abs(await instant("#clip-start") - (base + 500)) > msTolerance || Math.abs(await instant("#clip-end") - (base + 3500)) > msTolerance) {
      throw new Error(`drag selection: ${await page.locator("#clip-start").inputValue()} – ${await page.locator("#clip-end").inputValue()}`);
    }
    if (await instant("#transcript-start") !== base || await instant("#transcript-end") !== base + 4000) {
      throw new Error(`transcript range: ${await page.locator("#transcript-start").inputValue()} – ${await page.locator("#transcript-end").inputValue()}`);
    }
    await page.mouse.move(xAt(3000), y);
    await page.mouse.down();
    await page.mouse.move(xAt(7000), y, { steps: 8 });
    await page.mouse.up();
    if (!(await page.locator("#tl-selection").textContent()).includes(t("The selection contains a gap; a clip cannot be made across it."))) throw new Error("selection across the gap not flagged");
    await bar.focus();
    await page.keyboard.press("Home");
    await page.keyboard.press("s");
    for (let i = 0; i < 3; i++) await page.keyboard.press("ArrowRight");
    await page.keyboard.press("e");
    if (await instant("#clip-start") !== base || await instant("#clip-end") !== base + 3000) {
      throw new Error(`keyboard selection: ${await page.locator("#clip-start").inputValue()} – ${await page.locator("#clip-end").inputValue()}`);
    }
    const valueText = await bar.getAttribute("aria-valuetext");
    if (!valueText.includes("00:00:03") || !valueText.includes(t("Recorded"))) throw new Error(`aria-valuetext: ${valueText}`);
    await page.keyboard.press("0");
    if (await page.locator("#tl-overview").isVisible()) throw new Error("overview visible at whole-day zoom");
    const bandFill = () => page.locator("#tl-svg .tl-band").first().evaluate((element) => getComputedStyle(element).fill);
    const lightFill = await bandFill();
    await page.emulateMedia({ colorScheme: "dark" });
    const darkFill = await bandFill();
    await page.emulateMedia({ colorScheme: "light" });
    if (lightFill === darkFill) throw new Error(`band fill ignores the colour scheme: ${lightFill}`);
    await times(page.locator("#track-rows tr").nth(0), "Start");
    await times(page.locator("#track-rows tr").nth(0), "End");
    const clipStart = await page.locator("#clip-start").inputValue();
    const clipEnd = await page.locator("#clip-end").inputValue();
    if (Date.parse(clipStart + "Z") !== Date.parse("2026-01-01T00:00:00.100Z") ||
        Date.parse(clipEnd + "Z") !== Date.parse("2026-01-01T00:00:02.100Z")) {
      throw new Error(`Track boundaries lost millisecond precision: ${clipStart}, ${clipEnd}`);
    }
    await page.locator("#clip-form").getByLabel(t("Title"), { exact: true }).fill("Test clip");
    await page.getByRole("button", { name: t("Create clip"), exact: true }).click();
    await page.getByText("Test clip", { exact: true }).first().waitFor();
    await page.getByRole("button", { name: t("Share ({hours} h)").replace("{hours}", "24"), exact: true }).click({ timeout: 15000 });
    await page.locator("#share-result a").waitFor();
    const shared = await page.locator("#share-result a").getAttribute("href");
    if (!shared.includes("/share/")) throw new Error("Missing share link");
    // Clip options and original segment downloads.
    const formatCell = await page.locator("#clip-rows tr").first().locator("td").nth(1).textContent();
    if (formatCell !== "MP3 192k") throw new Error(`clip format cell: ${formatCell}`);
    if (await page.locator("#clip-bitrate").inputValue() !== "192k") throw new Error("MP3 default bit rate not selected");
    await page.locator("#clip-format").selectOption("opus");
    if (await page.locator("#clip-bitrate").inputValue() !== "96k" || await page.locator("#clip-sample-rate-field").isVisible()) {
      throw new Error("Opus fields");
    }
    await page.locator("#clip-format").selectOption("mp3");
    await page.locator("#clip-sample-rate").selectOption("22050");
    if (!await page.locator('#clip-bitrate option[value="320k"]').isDisabled() || await page.locator("#clip-bitrate").inputValue() !== "160k") {
      throw new Error("MP3 low-rate bit rates not limited");
    }
    await page.locator("#clip-sample-rate").selectOption("0");
    await page.locator("#clip-format").selectOption({ label: t("Original (no re-encoding)") });
    for (const id of ["#clip-bitrate-field", "#clip-channels-field", "#clip-sample-rate-field"]) {
      if (await page.locator(id).isVisible()) throw new Error(`${id} visible for the original format`);
    }
    if (!(await page.locator("#clip-format-hint").textContent()).includes(t("Cheapest: the recorded audio is cut at frame boundaries without re-encoding, so the clip may start or end a few hundredths of a second off. All selected recordings must have the same format."))) throw new Error("copy hint missing");
    await page.getByRole("button", { name: t("Create clip"), exact: true }).click();
    await page.getByText(t("Recordings in this format cannot be kept unchanged; choose MP3, Opus or FLAC")).first().waitFor();
    await page.locator("#clip-format").selectOption("mp3");
    const download = page.locator("#segment-rows a", { hasText: t("Download") }).first();
    const href = await download.getAttribute("href");
    if (!href.endsWith("?download=1") || await download.getAttribute("download") === null) throw new Error(`segment download link: ${href}`);
    const disposition = await page.evaluate(async (url) => (await fetch(url)).headers.get("content-disposition"), href);
    if (!disposition || !disposition.includes("test_20260101T000000Z_1.wav")) throw new Error(`segment download: ${disposition}`);
    const segmentCells = await page.locator("#segment-rows tr").first().locator("td").allTextContents();
    if (segmentCells.length !== 2 || !segmentCells[0].startsWith("00:00:00 – 00:00:02") || !segmentCells[0].includes("0:02 · WAV")) throw new Error(`segment row: ${segmentCells}`);
    // Station time zone: shown and typed in station time, UTC on request.
    const wallOf = async (id) => new Date(await page.locator(id).inputValue() + "Z").toISOString().slice(0, 23);
    await edit("Station details");
    await page.getByLabel(t("Time zone (IANA name, for display)")).fill("Europe/Budapest");
    await page.getByLabel(t("Place"), { exact: true }).fill("Budapest");
    await page.getByLabel(t("Country (two-letter ISO code)")).fill("hu");
    await page.getByRole("button", { name: t("Save station"), exact: true }).click();
    await saved();
    await page.getByText("Budapest, HU · Europe/Budapest").first().waitFor({ state: "attached" });
    await view("listen");
    await page.getByRole("button", { name: t("Load timeline"), exact: true }).click();
    await page.locator("#track-rows tr").nth(0).getByText("01:00:00 – 01:00:02").waitFor();
    if (await wallOf("#clip-start") !== "2026-01-01T01:00:00.100") {
      throw new Error(`clip start not converted to station time: ${await page.locator("#clip-start").inputValue()}`);
    }
    await times(page.locator("#track-rows tr").nth(1), "Start");
    if (await wallOf("#clip-start") !== "2026-01-01T01:00:02.100") {
      throw new Error(`station-time fill: ${await page.locator("#clip-start").inputValue()}`);
    }
    const note = await page.locator("#time-zone-note").textContent();
    if (!note.includes("Europe/Budapest (UTC+01:00)")) throw new Error(`zone note: ${note}`);
    await page.getByLabel(t("Show and enter times in")).selectOption("utc");
    await page.locator("#track-rows tr").nth(0).getByText("00:00:00 – 00:00:02").waitFor();
    if (await wallOf("#clip-start") !== "2026-01-01T00:00:02.100") {
      throw new Error(`UTC mode: ${await page.locator("#clip-start").inputValue()}`);
    }
    await page.getByLabel(t("Show and enter times in")).selectOption("station");
    await page.getByLabel(t("Playback start"), { exact: true }).fill("2026-01-01T01:00:00.500");
    await page.getByRole("button", { name: t("Play back"), exact: true }).click();
    await page.waitForFunction(() => document.getElementById("playing-track").textContent.includes("First"), null, { timeout: 5000 });
    // Play in the segment and title lists starts playback by itself. Playback
    // never gets from one of these places to the next on its own: the third
    // segment comes after a gap.
    const plays = async (what, act, segment, title) => {
      await act();
      await page.waitForFunction(([src, text]) => {
        const audio = document.getElementById("audio");
        return audio.currentSrc.endsWith(src) && !audio.paused && document.getElementById("playing-track").textContent.includes(text);
      }, [`/api/timeshift/segment/${segment}`, title], { timeout: 5000 }).catch(() => { throw new Error(`${what} did not start segment ${segment}`); });
    };
    const playIn = (row) => row.getByRole("button", { name: t("Play"), exact: true }).click();
    await page.locator("#segments-details").evaluate((details) => { details.open = true; });
    await plays("Play of a segment", () => playIn(page.locator("#segment-rows tr").filter({ hasText: t("Salvaged") })), 3, "");
    await plays("Play of a title", () => playIn(page.locator("#track-rows tr").filter({ hasText: "First" })), 1, "First");
    if (await wallOf("#play-time") !== "2026-01-01T01:00:00.100") throw new Error(`time of the played title: ${await page.locator("#play-time").inputValue()}`);
    // A title that began while nothing was recorded plays from the next recording.
    await plays("Play in a gap", () => page.evaluate(() => { playFrom(Date.parse("2026-01-01T00:00:04.500Z")); }), 3, "");
    // A shared link with a day and a moment.
    await page.goto(`${process.argv[2]}/?station=1&date=2026-01-01&t=2026-01-01T00:00:01Z`);
    await page.locator("#tl").waitFor();
    if (await page.locator("#tl-whole").textContent() !== t("Whole day")) throw new Error("timeline buttons not translated");
    if (await page.locator("#day").inputValue() !== "2026-01-01") throw new Error("link date not applied");
    if (await wallOf("#play-time") !== "2026-01-01T01:00:01.000") throw new Error(`link moment: ${await page.locator("#play-time").inputValue()}`);
    await page.getByRole("button", { name: t("Log out"), exact: true }).click();
    await page.getByRole("button", { name: t("Log in"), exact: true }).waitFor();
    const protectedStatus = await page.evaluate(async () => (await fetch("/api/settings")).status);
    if (protectedStatus !== 401) throw new Error(`settings after logout: HTTP ${protectedStatus}`);
    if (errors.length) throw new Error(errors.join("\n"));
  } finally {
    await browser.close();
  }
})().catch((error) => { console.error(error); process.exitCode = 1; });
