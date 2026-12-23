"use strict";
// Unit test of web/llm.js, run by TestLLMScriptAsksOnlyWhatTheUserMayRead with
// plain node (no packages). The script runs against a small fake page and API.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const script = fs.readFileSync(path.join(__dirname, "../web/llm.js"), "utf8");

// pollPage runs one poll of the page for a user role, with OASA_LLM_USERS on or
// off, and then shows a day. The fake API refuses what the server refuses.
async function pollPage(role, users) {
  const elements = new Map();
  const element = (id) => {
    if (!elements.has(id)) {
      elements.set(id, { id, value: "", hidden: true, elements: [], dataset: {}, addEventListener() {}, replaceChildren() {}, append() {}, contains: () => false });
    }
    return elements.get(id);
  };
  element("station-select").value = "1";
  element("llm-summary-lang").value = "en";
  const requests = [];
  const page = vm.createContext({
    $: element, URLSearchParams, notice() {}, t: (text) => text, updateOptions() {}, utcDay: () => "2026-01-01",
    currentUser: { role }, transcriptPane: { lines: [] },
    document: { activeElement: null, createElement: () => ({ append() {} }) },
    request: async (url) => {
      const name = url.split("?")[0];
      requests.push(name);
      if (name !== "/api/llm/status" && role !== "admin" && !users) throw new Error("Administrator rights required");
      if (name === "/api/llm/status") {
        return { users, order: ["local"], targets: ["en"], providers: [{ name: "local", model: "fake", configured: true, listed: true }] };
      }
      return name === "/api/llm/auto" ? { translate_to: [] } : { results: [], jobs: [] };
    },
  });
  vm.runInContext(script, page);
  await page.loadLLM();
  await page.llmPaneLoad("1", "2026-01-01");
  return { requests, pane: !element("llm-pane").hidden, auto: !element("llm-auto").hidden };
}

(async () => {
  const all = ["/api/llm/status", "/api/llm/auto", "/api/llm/results"];
  // Language models are for administrators only by default: another user's
  // page asks for nothing it is refused, which would stop its whole refresh.
  assert.deepEqual(await pollPage("user", false), { requests: ["/api/llm/status"], pane: false, auto: false });
  assert.deepEqual(await pollPage("user", true), { requests: all, pane: true, auto: true });
  assert.deepEqual(await pollPage("admin", false), { requests: all, pane: true, auto: true });
})().catch((err) => { console.error(err); process.exitCode = 1; });
