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
    await page.getByLabel("Day (UTC)").fill("2026-01-01");
    await page.getByRole("button", { name: "Load timeline" }).click();
    await page.getByText("First", { exact: true }).waitFor();
    await page.getByText("Second", { exact: true }).waitFor();
    await page.getByLabel("Playback start (UTC)").fill("2026-01-01T00:00:00.500");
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
    if (errors.length) throw new Error(errors.join("\n"));
  } finally {
    await browser.close();
  }
})().catch((error) => { console.error(error); process.exitCode = 1; });
