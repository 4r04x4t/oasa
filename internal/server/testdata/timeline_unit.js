"use strict";
// Unit test of web/timeline.js, run by TestTimelineScriptHelpers with plain
// node (no packages). The component runs against a small fake DOM.
const assert = require("node:assert/strict");
const T = require("../web/timeline.js");
const H = T.helpers;
const at = (iso) => Date.parse(iso);
const MIN = 60000;
const HOUR = 60 * MIN;

// (1) scaleOf round trip.
{
  const scale = H.scaleOf(at("2026-12-09T00:00:00Z"), at("2026-12-10T00:00:00Z"), 1234);
  for (const ms of [at("2026-12-09T00:00:00Z"), at("2026-12-09T13:37:12.345Z"), at("2026-12-09T23:59:59.999Z")]) {
    assert.ok(Math.abs(scale.ms(scale.x(ms)) - ms) <= 1);
  }
  assert.equal(scale.x(at("2026-12-09T12:00:00Z")), 617);
}

// (2) UTC day, hourly ticks: 00 … 23.
{
  const labels = H.ticks(at("2026-12-09T00:00:00Z"), at("2026-12-10T00:00:00Z"), HOUR, "UTC").map((tick) => tick.label);
  assert.deepEqual(labels, Array.from({ length: 24 }, (_, i) => String(i).padStart(2, "0")));
}
// (3) Budapest spring forward: 23 hours, no 02.
{
  const list = H.ticks(at("2026-03-28T23:00:00Z"), at("2026-03-29T22:00:00Z"), HOUR, "Europe/Budapest");
  assert.equal(list.length, 23);
  assert.ok(!list.some((tick) => tick.label === "02"));
  assert.equal(list[0].label, "00");
  assert.equal(list[3].label, "04");
}
// (4) Budapest fall back: 25 hours, 02 twice.
{
  const list = H.ticks(at("2026-10-24T22:00:00Z"), at("2026-10-25T23:00:00Z"), HOUR, "Europe/Budapest");
  assert.equal(list.length, 25);
  assert.equal(list.filter((tick) => tick.label === "02").length, 2);
}
// (5) Kathmandu (+05:45): hourly ticks at UTC :15.
{
  const list = H.ticks(at("2026-12-09T00:00:00Z"), at("2026-12-09T06:00:00Z"), HOUR, "Asia/Kathmandu");
  assert.ok(list.length >= 5);
  for (const tick of list) assert.equal(new Date(tick.ms).getUTCMinutes(), 15);
  assert.equal(list[0].label, "06");
}
// Short intervals show minutes.
assert.deepEqual(H.ticks(at("2026-12-09T10:00:00Z"), at("2026-12-09T10:03:00Z"), MIN, "UTC").map((tick) => tick.label),
  ["10:00", "10:01", "10:02"]);
assert.equal(H.tickInterval(24 * HOUR, 1200), 3 * HOUR);
assert.equal(H.tickInterval(24 * HOUR, 400), 6 * HOUR);
assert.equal(H.tickInterval(5 * MIN, 1200), MIN);
assert.equal(H.tickInterval(HOUR, 1200), 5 * MIN);

// (6) snapTime.
assert.equal(H.snapTime(1000, [0, 1200, 5000], 300), 1200);
assert.equal(H.snapTime(1000, [0, 1400, 5000], 300), 1000);
assert.equal(H.snapTime(1000, [700, 1200], 300), 1200);

// (7) stateAt.
const data = {
  bands: [{ start: 0, end: 100, salvaged: false }, { start: 200, end: 300, salvaged: true }],
  gaps: [{ start: 100, end: 200 }, { start: 300, end: 1000 }],
  pending: { start: 900, end: 1000 },
};
assert.equal(H.stateAt(data, 0), "recorded");
assert.equal(H.stateAt(data, 99), "recorded");
assert.equal(H.stateAt(data, 100), "gap");
assert.equal(H.stateAt(data, 250), "salvaged");
assert.equal(H.stateAt(data, 950), "pending");
assert.equal(H.stateAt(data, 500), "gap");

// (8) nextRecorded.
assert.equal(H.nextRecorded(data.bands, 150), 200);
assert.equal(H.nextRecorded(data.bands, 50), 50);
assert.equal(H.nextRecorded(data.bands, 300), null);

// A recording starts at a fraction of a millisecond; the time given for it
// must not lie before its audio, and its edge must not count as a gap.
{
  const precise = H.normalize({ window: { start: "2026-12-09T12:00:00Z", end: "2026-12-09T13:00:00Z" }, now: "2026-12-09T14:00:00Z",
    bands: [{ start: "2026-12-09T12:00:20.123456789Z", end: "2026-12-09T12:05:20.987654321Z", kind: "recorded" }],
    gaps: [{ start: "2026-12-09T12:00:00Z", end: "2026-12-09T12:00:20.123456789Z" }, { start: "2026-12-09T12:05:20.987654321Z", end: "2026-12-09T13:00:00Z" }] });
  const first = at("2026-12-09T12:00:20.124Z");
  const last = at("2026-12-09T12:05:20.987Z");
  assert.equal(H.nextRecorded(precise.bands, at("2026-12-09T12:00:05Z")), first);
  assert.equal(H.snapTime(first - 500, precise.gaps.map((gap) => gap.end), 1000), first);
  assert.equal(H.rangeHasGap(precise.gaps, first, last), false);
}

// (9) rangeHasGap is half-open.
assert.equal(H.rangeHasGap(data.gaps, 0, 100), false);
assert.equal(H.rangeHasGap(data.gaps, 0, 101), true);
assert.equal(H.rangeHasGap(data.gaps, 200, 300), false);
assert.equal(H.rangeHasGap(data.gaps, 199, 250), true);

// (10) titleSpans.
{
  const spans = H.titleSpans([{ ms: 100, title: "A" }, { ms: 300, title: "B" }, { ms: 700, title: "C" }], "Before",
    [{ start: 0, end: 500 }], 0, 1000);
  assert.deepEqual(spans, [
    { start: 0, end: 100, title: "Before" },
    { start: 100, end: 300, title: "A" },
    { start: 300, end: 500, title: "B" },
    { start: 700, end: 700, title: "C" },
  ]);
  assert.deepEqual(H.titleSpans([{ ms: 50, title: "X" }], "", [], 0, 1000), [{ start: 50, end: 50, title: "X" }]);
  // metadata-dynamics: a reconnect that carried "A" restarts it at the
  // connection's start; an empty title only ends the title before it.
  assert.deepEqual(H.titleSpans([{ ms: 100, title: "A" }, { ms: 800, title: "" }], "",
    [{ start: 0, end: 200 }, { start: 500, end: 1000, carried: "A" }], 0, 1000), [
    { start: 100, end: 200, title: "A" },
    { start: 500, end: 800, title: "A" },
    { start: 800, end: 1000, title: "" },
  ]);
}

// (11) transcriptRange.
assert.deepEqual(H.transcriptRange(at("2026-01-01T00:00:00.500Z"), at("2026-01-01T00:00:03.500Z")),
  { start: at("2026-01-01T00:00:00Z"), end: at("2026-01-01T00:00:04Z") });
assert.deepEqual(H.transcriptRange(2000, 3000), { start: 2000, end: 3000 });
// An edge at a gap is rounded into the recording; a gap elsewhere is ignored.
assert.deepEqual(H.transcriptRange(20124, 59900, [{ start: 0, end: 20124 }, { start: 59900, end: 90000 }]), { start: 21000, end: 59000 });
assert.deepEqual(H.transcriptRange(20124, 59900, [{ start: 0, end: 19000 }, { start: 60000, end: 90000 }]), { start: 20000, end: 60000 });
assert.deepEqual(H.transcriptRange(20000, 60000, [{ start: 0, end: 20000 }, { start: 60000, end: 90000 }]), { start: 20000, end: 60000 });

// (12) keyStep per zoom.
assert.equal(H.keyStep(24 * HOUR), 5 * MIN);
assert.equal(H.keyStep(6 * HOUR), MIN);
assert.equal(H.keyStep(HOUR), 30000);
assert.equal(H.keyStep(15 * MIN), 5000);
assert.equal(H.keyStep(5 * MIN), 1000);

// (13) formatDuration in English and (stub) Hungarian.
const fill = (text, vars) => text.replace(/\{(\w+)\}/g, (_, key) => String(vars[key]));
const en = (text, vars) => fill(text, vars);
const hu = (text, vars) => fill({ "{h} h {m} min": "{h} óra {m} perc", "{m} min {s} s": "{m} perc {s} mp", "{s} s": "{s} mp" }[text], vars);
assert.equal(H.formatDuration(2 * HOUR + 5 * MIN + 10000, en), "2 h 5 min");
assert.equal(H.formatDuration(5 * MIN + 10000, en), "5 min 10 s");
assert.equal(H.formatDuration(4000, en), "4 s");
assert.equal(H.formatDuration(2 * HOUR + 5 * MIN, hu), "2 óra 5 perc");
assert.equal(H.formatDuration(61000, hu), "1 perc 1 mp");
assert.deepEqual(H.zoomLevels(24 * HOUR), [24 * HOUR, 6 * HOUR, 3 * HOUR, HOUR, 15 * MIN, 5 * MIN]);
assert.deepEqual(H.zoomLevels(2 * HOUR), [2 * HOUR, HOUR, 15 * MIN, 5 * MIN]);

// ---- The component against a fake DOM ----

class FakeElement {
  constructor(doc, tag, id) {
    this.ownerDocument = doc;
    this.tagName = tag;
    this.id = id || "";
    this.attributes = new Map();
    this.children = [];
    this.listeners = {};
    this.style = {};
    this.hidden = false;
    this.disabled = false;
    this.text = "";
    this.clientWidth = 0;
  }
  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  getAttribute(name) { return this.attributes.has(name) ? this.attributes.get(name) : null; }
  removeAttribute(name) { this.attributes.delete(name); }
  toggleAttribute(name, force) { if (force) this.attributes.set(name, ""); else this.attributes.delete(name); return Boolean(force); }
  appendChild(child) { this.children.push(child); return child; }
  replaceChildren(...children) { this.children = children; }
  set textContent(value) { this.text = String(value); this.children = []; }
  get textContent() { return this.text + this.children.map((child) => child.textContent).join(""); }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  removeEventListener(type, fn) { this.listeners[type] = (this.listeners[type] || []).filter((item) => item !== fn); }
  fire(type, event = {}) {
    const full = { button: 0, pointerId: 1, shiftKey: false, preventDefault() {}, ...event };
    for (const fn of this.listeners[type] || []) fn(full);
  }
  getBoundingClientRect() { return { left: 0, width: this.clientWidth }; }
  setPointerCapture() {}
  releasePointerCapture() {}
  all(predicate, out = []) {
    for (const child of this.children) {
      if (predicate(child)) out.push(child);
      child.all(predicate, out);
    }
    return out;
  }
}

const doc = { elements: new Map(), activeElement: null, visibilityState: "visible" };
doc.getElementById = (id) => doc.elements.get(id) || null;
doc.createElementNS = (_, tag) => new FakeElement(doc, tag);
for (const id of ["tl", "tl-summary", "tl-overview", "tl-bar", "tl-svg", "tl-tip", "tl-selection", "tl-zoom-out", "tl-zoom-in",
  "tl-whole", "tl-earlier", "tl-later", "tl-prev", "tl-next", "tl-play", "tl-set-start", "tl-set-end", "tl-clear"]) {
  doc.elements.set(id, new FakeElement(doc, "div", id));
}
const $ = (id) => doc.elements.get(id);
$("tl-bar").clientWidth = 1200;
const classOf = (element) => element.getAttribute("class") || "";
const withClass = (name) => $("tl-svg").all((element) => classOf(element).split(" ").includes(name));

const played = [];
const selected = [];
const notices = [];
const t = (text, vars) => (vars ? fill(text, vars) : text);
const timeline = T.createTimeline($("tl"), {
  t, language: "en",
  onPlay: (ms) => played.push(ms), onSelect: (start, end) => selected.push([start, end]), onNotice: (text) => notices.push(text),
});
const day = at("2026-12-09T00:00:00Z");
const iso = (ms) => new Date(ms).toISOString();
const response = {
  window: { start: iso(day), end: iso(day + 24 * HOUR) },
  bands: [{ start: iso(day), end: iso(day + 6 * HOUR), kind: "recorded" }, { start: iso(day + 7 * HOUR), end: iso(day + 8 * HOUR), kind: "salvaged" }],
  gaps: [{ start: iso(day + 6 * HOUR), end: iso(day + 7 * HOUR) }, { start: iso(day + 8 * HOUR), end: iso(day + 24 * HOUR) }],
  pending: null,
  metadata_coverage: [{ start: iso(day), end: iso(day + 8 * HOUR) }],
  tracks: [{ timestamp_epoch: (day + HOUR) / 1000, raw_text: "<img src=x onerror=alert(1)> Song" }],
  track_before: { raw_text: "Night show" },
  recorded_sec: 7 * 3600,
  now: iso(day + 36 * HOUR),
};
timeline.load(response);
const labels = () => withClass("tl-tick-label").map((element) => element.textContent);
assert.deepEqual(labels(), ["00", "03", "06", "09", "12", "15", "18", "21"]);
assert.equal($("tl-bar").getAttribute("aria-valuemax"), "86400");
assert.equal(withClass("tl-band").length, 2);
assert.equal(withClass("salvaged").length, 1);
assert.equal(withClass("tl-gap").length, 2);
assert.equal($("tl-summary").textContent, "Recorded 7 h 0 min of 24 h 0 min; 2 gaps; 1 salvaged parts.");
assert.equal($("tl-overview").getAttribute("hidden"), "");
assert.equal(timeline.wantsLiveReload(), false);
// Titles are text, never markup.
assert.ok(!$("tl-svg").all((element) => element.tagName === "img").length);
assert.ok(withClass("tl-title-label").some((element) => element.textContent.startsWith("<img src=x")));

// The time zone changes the labels, not the window.
timeline.setTimeZone("Europe/Budapest");
assert.deepEqual(labels(), ["03", "06", "09", "12", "15", "18", "21", "00"]);
assert.equal($("tl-bar").getAttribute("aria-valuemax"), "86400");
timeline.setTimeZone("UTC");

// A click plays; a click in a gap plays from the next recording.
const xOf = (ms) => ((ms - day) / (24 * HOUR)) * 1200;
$("tl-bar").fire("pointerdown", { clientX: xOf(day + HOUR) });
$("tl-bar").fire("pointerup", { clientX: xOf(day + HOUR) });
assert.equal(played.length, 1);
assert.ok(Math.abs(played[0] - (day + HOUR)) < 2 * MIN);
$("tl-bar").fire("pointerdown", { clientX: xOf(day + 6.5 * HOUR) });
$("tl-bar").fire("pointerup", { clientX: xOf(day + 6.5 * HOUR) });
assert.equal(played[1], day + 7 * HOUR);
assert.equal(notices.pop(), "No audio at this time; playing from the next recording.");
$("tl-bar").fire("pointerdown", { clientX: xOf(day + 20 * HOUR) });
$("tl-bar").fire("pointerup", { clientX: xOf(day + 20 * HOUR) });
assert.equal(played.length, 2);
assert.equal(notices.pop(), "No audio at this time");

// A drag selects (Shift turns snapping off); the selection text warns of gaps.
$("tl-bar").fire("pointerdown", { clientX: 100 });
$("tl-bar").fire("pointermove", { clientX: 400, shiftKey: true });
$("tl-bar").fire("pointerup", { clientX: 400, shiftKey: true });
assert.equal(selected.length, 1);
assert.equal(selected[0][0], day + 2 * HOUR);
assert.equal(selected[0][1], day + 8 * HOUR);
assert.match($("tl-selection").textContent, /^Selection: 02:00:00 – 08:00:00 \(6 h 0 min\) The selection contains a gap/);
assert.deepEqual(timeline.getSelection(), { start: day + 2 * HOUR, end: day + 8 * HOUR });
// Without Shift the start snaps to a nearby change (the band edge at 06:00).
$("tl-bar").fire("pointerdown", { clientX: xOf(day + 6 * HOUR) + 3 });
$("tl-bar").fire("pointermove", { clientX: xOf(day + 10 * HOUR) });
$("tl-bar").fire("pointerup", { clientX: xOf(day + 10 * HOUR) });
assert.equal(selected[1][0], day + 6 * HOUR);

// Keyboard: Home, S, ten steps right, E (after clearing the selection).
$("tl-clear").fire("click");
assert.equal(timeline.getSelection(), null);
$("tl-bar").fire("focus");
doc.activeElement = $("tl-bar");
$("tl-bar").fire("keydown", { key: "Home" });
assert.equal($("tl-bar").getAttribute("aria-valuenow"), "0");
assert.match($("tl-bar").getAttribute("aria-valuetext"), /^00:00:00, Recorded, Night show$/);
$("tl-bar").fire("keydown", { key: "s" });
for (let i = 0; i < 10; i++) $("tl-bar").fire("keydown", { key: "ArrowRight" });
$("tl-bar").fire("keydown", { key: "e" });
assert.deepEqual(selected[2], [day, day + 50 * MIN]);
$("tl-bar").fire("keydown", { key: "]" });
assert.equal($("tl-bar").getAttribute("aria-valuenow"), String(3600));
// Zoom follows the cursor; 0 shows the whole day.
$("tl-bar").fire("keydown", { key: "+" });
assert.equal($("tl-overview").getAttribute("hidden"), null);
assert.equal($("tl-zoom-out").disabled, false);
assert.deepEqual(labels().slice(0, 3), ["00:00", "00:30", "01:00"]);
for (let i = 0; i < 6; i++) $("tl-bar").fire("keydown", { key: "+" });
assert.equal($("tl-zoom-in").disabled, true);
$("tl-bar").fire("keydown", { key: "0" });
assert.equal($("tl-overview").getAttribute("hidden"), "");
// Inputs drive the selection; clear() empties everything.
timeline.setSelection(day + HOUR, day + 2 * HOUR);
assert.equal(withClass("tl-sel").length, 1);
timeline.setSelection(NaN, day);
assert.equal(withClass("tl-sel").length, 0);
// The playhead moves only the line.
timeline.setPlayhead(day + 12 * HOUR);
setTimeout(() => {
  assert.equal(withClass("tl-playhead")[0].getAttribute("x1"), "600.00");
  // A live window asks for reloads; a pending tail is reported as such.
  timeline.load({ ...response, now: iso(day + 9 * HOUR), pending: { start: iso(day + 8 * HOUR), end: iso(day + 9 * HOUR) } });
  assert.equal(timeline.wantsLiveReload(), true);
  $("tl-bar").fire("pointerdown", { clientX: xOf(day + 8.5 * HOUR) });
  $("tl-bar").fire("pointerup", { clientX: xOf(day + 8.5 * HOUR) });
  assert.equal(notices.pop(), "This part is still being recorded and is not available yet.");
  timeline.clear();
  assert.equal($("tl-svg").children.length, 0);
  assert.equal($("tl-bar").getAttribute("aria-valuemax"), "0");
  timeline.destroy();
  console.log("timeline.js ok");
}, 50);
