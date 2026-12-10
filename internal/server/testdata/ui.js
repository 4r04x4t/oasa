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
  const browser = await playwright.chromium.launch({
    executablePath: process.env.PLAYWRIGHT_EXECUTABLE_PATH || "/usr/bin/brave",
    headless: true,
    args: ["--autoplay-policy=no-user-gesture-required"],
  });
  try {
    const page = await browser.newPage();
    const errors = [];
    page.on("pageerror", (error) => errors.push(error.message));
    await page.goto(process.argv[2]);
    await page.getByLabel("Identifier", { exact: true }).fill("TEST-IDENTITY-01");
    await page.getByLabel("Password", { exact: true }).fill("test-passphrase-long");
    await page.getByRole("button", { name: "Log in" }).click();
    await page.getByText("Local test", { exact: true }).first().waitFor();
    await page.getByRole("button", { name: "Edit" }).first().click();
    await page.getByLabel("Name", { exact: true }).fill("Local edited");
    await page.getByRole("button", { name: "Save station" }).click();
    await page.getByText("Local edited", { exact: true }).first().waitFor();
    await page.getByLabel("Day (UTC)", { exact: true }).fill("2026-01-01");
    await page.getByRole("button", { name: "Load timeline" }).click();
    await page.getByText("First", { exact: true }).waitFor();
    await page.getByText("Second", { exact: true }).waitFor();
    await page.getByLabel("Playback start", { exact: true }).fill("2026-01-01T00:00:00.500");
    await page.getByRole("button", { name: "Play back" }).click();
    await page.waitForFunction(() => document.getElementById("playing-track").textContent.includes("First"), null, { timeout: 5000 });
    await page.waitForFunction(() => document.getElementById("audio").currentSrc.endsWith("/api/timeshift/segment/2"), null, { timeout: 8000 });
    await page.waitForFunction(() => document.getElementById("playing-track").textContent.includes("Second"), null, { timeout: 5000 });
    await page.locator("#track-rows tr").nth(0).getByRole("button", { name: "Start" }).click();
    await page.locator("#track-rows tr").nth(1).getByRole("button", { name: "End" }).click();
    const clipStart = await page.locator("#clip-start").inputValue();
    const clipEnd = await page.locator("#clip-end").inputValue();
    if (Date.parse(clipStart + "Z") !== Date.parse("2026-01-01T00:00:00.100Z") ||
        Date.parse(clipEnd + "Z") !== Date.parse("2026-01-01T00:00:02.100Z")) {
      throw new Error(`Track boundaries lost millisecond precision: ${clipStart}, ${clipEnd}`);
    }
    await page.getByLabel("Title", { exact: true }).first().fill("Test clip");
    await page.getByRole("button", { name: "Create clip" }).click();
    await page.getByText("Test clip", { exact: true }).first().waitFor();
    await page.getByRole("button", { name: "Share (24 hours)" }).click({ timeout: 15000 });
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
    await page.locator("#clip-format").selectOption({ label: "Original (no re-encoding)" });
    for (const id of ["#clip-bitrate-field", "#clip-channels-field", "#clip-sample-rate-field"]) {
      if (await page.locator(id).isVisible()) throw new Error(`${id} visible for the original format`);
    }
    if (!(await page.locator("#clip-format-hint").textContent()).includes("without re-encoding")) throw new Error("copy hint missing");
    await page.getByRole("button", { name: "Create clip" }).click();
    await page.getByText("Recordings in this format cannot be kept unchanged; choose MP3, Opus or FLAC").first().waitFor();
    await page.locator("#clip-format").selectOption("mp3");
    const download = page.locator("#segment-rows a", { hasText: "Download" }).first();
    const href = await download.getAttribute("href");
    if (!href.endsWith("?download=1") || await download.getAttribute("download") === null) throw new Error(`segment download link: ${href}`);
    const disposition = await page.evaluate(async (url) => (await fetch(url)).headers.get("content-disposition"), href);
    if (!disposition || !disposition.includes("test_20260101T000000Z_1.wav")) throw new Error(`segment download: ${disposition}`);
    const segmentCells = await page.locator("#segment-rows tr").first().locator("td").allTextContents();
    if (segmentCells.length !== 8 || segmentCells[2] !== "0:02" || segmentCells[3] !== "WAV") throw new Error(`segment row: ${segmentCells}`);
    // Station time zone: shown and typed in station time, UTC on request.
    const wallOf = async (id) => new Date(await page.locator(id).inputValue() + "Z").toISOString().slice(0, 23);
    await page.getByRole("button", { name: "Edit" }).first().click();
    await page.getByLabel("Time zone (IANA name, for display)").fill("Europe/Budapest");
    await page.getByLabel("Place", { exact: true }).fill("Budapest");
    await page.getByLabel("Country (two-letter ISO code)").fill("hu");
    await page.getByRole("button", { name: "Save station" }).click();
    await page.getByText("· Budapest, HU · Europe/Budapest").first().waitFor();
    await page.getByRole("button", { name: "Load timeline" }).click();
    await page.locator("#track-rows tr").nth(0).getByText("2026-01-01 01:00:00 UTC+01:00").waitFor();
    if (await wallOf("#clip-start") !== "2026-01-01T01:00:00.100") {
      throw new Error(`clip start not converted to station time: ${await page.locator("#clip-start").inputValue()}`);
    }
    await page.locator("#track-rows tr").nth(1).getByRole("button", { name: "Start" }).click();
    if (await wallOf("#clip-start") !== "2026-01-01T01:00:02.100") {
      throw new Error(`station-time fill: ${await page.locator("#clip-start").inputValue()}`);
    }
    const note = await page.locator("#time-zone-note").textContent();
    if (!note.includes("Europe/Budapest (UTC+01:00)")) throw new Error(`zone note: ${note}`);
    await page.getByLabel("Show and enter times in").selectOption("utc");
    await page.locator("#track-rows tr").nth(0).getByText("2026-01-01 00:00:00 UTC").waitFor();
    if (await wallOf("#clip-start") !== "2026-01-01T00:00:02.100") {
      throw new Error(`UTC mode: ${await page.locator("#clip-start").inputValue()}`);
    }
    await page.getByLabel("Show and enter times in").selectOption("station");
    await page.getByLabel("Playback start", { exact: true }).fill("2026-01-01T01:00:00.500");
    await page.getByRole("button", { name: "Play back" }).click();
    await page.waitForFunction(() => document.getElementById("playing-track").textContent.includes("First"), null, { timeout: 5000 });
    if (errors.length) throw new Error(errors.join("\n"));
  } finally {
    await browser.close();
  }
})().catch((error) => { console.error(error); process.exitCode = 1; });
