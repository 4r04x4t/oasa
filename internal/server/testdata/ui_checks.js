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
      poll: () => refreshed(() => page.clock.runFor(10500)),
      get: (path) => page.evaluate(async (p) => (await fetch(p)).json(), path) });
  } finally {
    await browser.close();
  }
  if (failed) process.exitCode = 1;
})().catch((error) => { console.log(error.stack); process.exitCode = 2; });
