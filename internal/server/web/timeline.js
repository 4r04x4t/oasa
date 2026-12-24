"use strict";

// The visual timeline of the Archive section (window.OasaTimeline): a day
// bar drawn as SVG that shows recorded parts, gaps, salvaged parts, the part
// still being recorded, observed titles and the playback position. Clicking
// plays from a moment; dragging selects a range. It uses no libraries and no
// inline style attributes (the page's CSP forbids them): only SVG
// attributes, classes and CSSOM properties. Titles come from the stream and
// are untrusted, so they are only ever inserted as text.
//
// app.js passes in the translator (t), the language and callbacks; this file
// defines no other globals. Gaps are computed by the server with the daily
// archive's rules; the browser only hit-tests them. Times are instants in
// milliseconds; labels are shown in a time zone set by setTimeZone (UTC by
// default).
(() => {
  const SVG = "http://www.w3.org/2000/svg";
  const SECOND = 1000;
  const MINUTE = 60 * SECOND;
  const HOUR = 60 * MINUTE;
  const TICK_INTERVALS = [MINUTE, 5 * MINUTE, 15 * MINUTE, 30 * MINUTE, HOUR, 3 * HOUR, 6 * HOUR];
  const KEY_STEPS = [SECOND, 5 * SECOND, 10 * SECOND, 30 * SECOND, MINUTE, 5 * MINUTE];
  const ZOOM_SPANS = [6 * HOUR, 3 * HOUR, HOUR, 15 * MINUTE, 5 * MINUTE];
  const CLICK_PX = 5;
  const SNAP_PX = 6;
  const TRANSCRIPT_LIMIT = 4 * HOUR;
  const CLIP_LIMIT = 12 * HOUR;
  const LANE = { recording: 28, titles: 22, programmes: 22, axis: 18, spacing: 2 };

  // ---- Pure helpers (also used by the node unit test) ----

  function scaleOf(viewStart, viewEnd, width) {
    const span = Math.max(1, viewEnd - viewStart);
    const w = Math.max(1, width);
    return { x: (ms) => ((ms - viewStart) / span) * w, ms: (x) => viewStart + (x / w) * span };
  }

  // tickInterval is the shortest interval whose ticks are at least 64 px
  // apart.
  function tickInterval(spanMs, widthPx) {
    for (const interval of TICK_INTERVALS) {
      if ((widthPx * interval) / Math.max(1, spanMs) >= 64) return interval;
    }
    return TICK_INTERVALS[TICK_INTERVALS.length - 1];
  }

  const formats = new Map();
  function wallFormat(zone) {
    let format = formats.get(zone);
    if (!format) {
      format = new Intl.DateTimeFormat("en-GB", { timeZone: zone, hourCycle: "h23", hour: "2-digit", minute: "2-digit" });
      formats.set(zone, format);
    }
    return format;
  }

  function wallClock(ms, zone) {
    const out = { hour: 0, minute: 0 };
    for (const part of wallFormat(zone).formatToParts(new Date(ms))) {
      if (part.type === "hour") out.hour = Number(part.value) % 24;
      if (part.type === "minute") out.minute = Number(part.value);
    }
    return out;
  }

  const pad = (n) => String(n).padStart(2, "0");

  // ticks returns the instants in [viewStart, viewEnd) whose local wall
  // time in zone is a multiple of intervalMs. It steps through UTC-aligned
  // 5-minute instants (1-minute at the deepest zoom) and filters them by
  // their local time, which is exact across clock changes and for 30- and
  // 45-minute offsets, because every offset in use is a multiple of 15
  // minutes. Labels are "HH" for hourly or longer intervals, else "HH:MM".
  function ticks(viewStart, viewEnd, intervalMs, zone) {
    const step = intervalMs < 5 * MINUTE ? MINUTE : 5 * MINUTE;
    const out = [];
    for (let ms = Math.ceil(viewStart / step) * step; ms < viewEnd; ms += step) {
      const wall = wallClock(ms, zone);
      if (((wall.hour * 60 + wall.minute) * MINUTE) % intervalMs !== 0) continue;
      out.push({ ms, label: intervalMs >= HOUR ? pad(wall.hour) : `${pad(wall.hour)}:${pad(wall.minute)}` });
      if (out.length > 2000) break;
    }
    return out;
  }

  // keyStep is the arrow-key step: about 1/120 of the visible span, rounded
  // down to 1 s, 5 s, 10 s, 30 s, 1 min or 5 min.
  function keyStep(spanMs) {
    const raw = spanMs / 120;
    let step = KEY_STEPS[0];
    for (const candidate of KEY_STEPS) if (candidate <= raw) step = candidate;
    return step;
  }

  // snapTime moves ms to the nearest candidate within toleranceMs.
  function snapTime(ms, candidates, toleranceMs) {
    let best = ms;
    let distance = toleranceMs;
    for (const candidate of candidates) {
      const d = Math.abs(candidate - ms);
      if (d <= distance) { best = candidate; distance = d; }
    }
    return best;
  }

  // stateAt is "recorded", "salvaged", "pending" or "gap" at ms.
  function stateAt(data, ms) {
    for (const band of data.bands) {
      if (ms >= band.start && ms < band.end) return band.salvaged ? "salvaged" : "recorded";
    }
    if (data.pending && ms >= data.pending.start && ms < data.pending.end) return "pending";
    return "gap";
  }

  // nextRecorded is ms itself when it is recorded, otherwise the start of
  // the next band; null when nothing is recorded later.
  function nextRecorded(bands, ms) {
    for (const band of bands) {
      if (ms < band.end) return ms >= band.start ? ms : band.start;
    }
    return null;
  }

  // rangeHasGap reports whether a gap overlaps the half-open [start, end).
  function rangeHasGap(gaps, start, end) {
    return gaps.some((gap) => gap.start < end && gap.end > start);
  }

  // titleSpans turns title changes into spans: a title lasts until the next
  // change or the end of the verified metadata coverage it was seen in.
  // Changes outside coverage are ticks only (end === start). trackBefore
  // (the title playing when the window starts) begins at windowStart. A
  // coverage interval whose connection confirmed a still-playing title
  // (carried) restarts that title at its start. An empty title (a "no
  // title" entry or an ignored one) only ends the title before it.
  function titleSpans(tracks, trackBefore, coverage, windowStart, windowEnd) {
    const events = [];
    if (trackBefore) events.push({ ms: windowStart, title: trackBefore });
    for (const c of coverage) {
      if (c.carried && c.start >= windowStart && c.start < windowEnd) events.push({ ms: c.start, title: c.carried });
    }
    for (const track of tracks) {
      if (track.ms >= windowStart && track.ms < windowEnd) events.push(track);
    }
    events.sort((a, b) => a.ms - b.ms);
    const out = [];
    events.forEach((event, index) => {
      const covering = coverage.find((c) => event.ms >= c.start && event.ms < c.end);
      if (!covering) { out.push({ start: event.ms, end: event.ms, title: event.title }); return; }
      let end = Math.min(covering.end, windowEnd);
      for (let next = index + 1; next < events.length; next++) {
        if (events[next].ms > event.ms) { end = Math.min(end, events[next].ms); break; }
      }
      out.push({ start: event.ms, end: Math.max(event.ms, end), title: event.title });
    });
    return out;
  }

  // transcriptRange widens a range to whole seconds, as the transcript
  // inputs (step=1) require. An edge that would leave the recording that way
  // is moved into it instead: a transcript cannot cover a gap.
  function transcriptRange(start, end, gaps = []) {
    const from = Math.floor(start / SECOND) * SECOND;
    const to = Math.ceil(end / SECOND) * SECOND;
    return { start: from < start && rangeHasGap(gaps, from, start) ? from + SECOND : from,
      end: to > end && rangeHasGap(gaps, end, to) ? to - SECOND : to };
  }

  function formatDuration(ms, t) {
    const total = Math.max(0, Math.round(ms / SECOND));
    const h = Math.floor(total / 3600);
    const m = Math.floor((total % 3600) / 60);
    const s = total % 60;
    if (h > 0) return t("{h} h {m} min", { h, m });
    if (m > 0) return t("{m} min {s} s", { m, s });
    return t("{s} s", { s });
  }

  // zoomLevels lists the visible spans: the whole window, then the fixed
  // levels shorter than it.
  function zoomLevels(windowMs) {
    return [windowMs, ...ZOOM_SPANS.filter((span) => span < windowMs)];
  }

  // normalize converts a timeline response into milliseconds. A recording's
  // start (and the end of the gap before it) is rounded up: a moment before it
  // has no audio.
  function normalize(data) {
    const ms = (value) => Date.parse(value);
    const interval = (item) => ({ start: ms(item.start), end: ms(item.end) });
    const firstMs = typeof OasaTime !== "undefined" ? OasaTime.firstMs : require("./time.js").firstMs;
    const valid = (item) => Number.isFinite(item.start) && Number.isFinite(item.end) && item.end > item.start;
    const start = ms(data.window.start);
    const end = ms(data.window.end);
    return {
      start, end,
      now: Number.isFinite(ms(data.now)) ? ms(data.now) : Date.now(),
      bands: (data.bands || []).map((band) => ({ start: firstMs(band.start), end: ms(band.end), salvaged: band.kind === "salvaged" })).filter(valid),
      gaps: (data.gaps || []).map((gap) => ({ start: ms(gap.start), end: firstMs(gap.end) })).filter(valid),
      pending: data.pending && valid(interval(data.pending)) ? interval(data.pending) : null,
      coverage: (data.metadata_coverage || []).map((item) => ({ ...interval(item), carried: item.carried ? String(item.carried) : "" })).filter(valid),
      // Flapping entries are left out; "no title" and ignored entries keep
      // their place as the end of the title before them.
      tracks: (data.tracks || []).filter((track) => !track.flap)
        .map((track) => ({ ms: Math.round(Number(track.timestamp_epoch) * 1000), title: track.no_title || track.ignored ? "" : String(track.raw_text || "") }))
        .filter((track) => Number.isFinite(track.ms)),
      trackBefore: data.track_before && data.track_before.raw_text ? String(data.track_before.raw_text) : "",
      // Programme guide entries (start_time/end_time from the EPG feature).
      programmes: (data.programmes || []).map((p) => {
        const span = { start: ms(p.start_time || p.start), end: ms(p.end_time || p.end) };
        const recorded = Number(p.recorded_seconds);
        const partial = Number.isFinite(recorded) && recorded * 1000 < span.end - span.start - 1000;
        return { ...span, title: String(p.title || ""), observed: Boolean(p.observed), partial };
      }).filter(valid),
      recordedMs: Number(data.recorded_sec) * 1000 || 0,
    };
  }

  const helpers = { scaleOf, tickInterval, ticks, keyStep, snapTime, stateAt, nextRecorded, rangeHasGap, titleSpans,
    transcriptRange, formatDuration, zoomLevels, normalize };

  // ---- The timeline component ----

  function createTimeline(root, options) {
    const t = options.t;
    const doc = root.ownerDocument;
    const el = (id) => doc.getElementById(id);
    const bar = el("tl-bar");
    const svg = el("tl-svg");
    const overview = el("tl-overview");
    const tip = el("tl-tip");
    const locale = !options.language || options.language === "en" ? "en-GB" : options.language;
    const noop = () => {};
    const onPlay = options.onPlay || noop;
    const onSelect = options.onSelect || noop;
    const onNotice = options.onNotice || noop;

    let data = null;
    let zone = "UTC";
    let clockFormat = null;
    let dateFormat = null;
    let levels = [];
    let zoom = 0;
    let view = { start: 0, end: 1 };
    let cursor = null;
    let cursorUsed = false;
    let playhead = null;
    let selection = null;
    let pendingStart = null;
    let drag = null;
    let titles = [];
    let changePoints = [];
    let width = 0;
    let playheadLine = null;
    let frame = 0;
    const listeners = [];

    function listen(target, type, fn, opts) {
      target.addEventListener(type, fn, opts);
      listeners.push(() => target.removeEventListener(type, fn, opts));
    }

    function node(name, attributes, parent, className) {
      const element = doc.createElementNS(SVG, name);
      for (const [key, value] of Object.entries(attributes || {})) element.setAttribute(key, String(value));
      if (className) element.setAttribute("class", className);
      if (parent) parent.appendChild(element);
      return element;
    }

    function setFormats() {
      clockFormat = new Intl.DateTimeFormat(locale, { timeZone: zone, hourCycle: "h23", hour: "2-digit", minute: "2-digit", second: "2-digit" });
      dateFormat = new Intl.DateTimeFormat(locale, { timeZone: zone, year: "numeric", month: "2-digit", day: "2-digit" });
    }
    setFormats();

    // timeText shows ms as a local clock time, with the date when the window
    // covers more than one local day.
    function timeText(ms) {
      const date = new Date(ms);
      const clock = clockFormat.format(date);
      if (!data) return clock;
      const multiDay = dateFormat.format(new Date(data.start)) !== dateFormat.format(new Date(data.end - 1));
      return multiDay ? `${dateFormat.format(date)} ${clock}` : clock;
    }

    function stateText(state) {
      return { recorded: t("Recorded"), salvaged: t("Salvaged recording"), pending: t("Recording in progress, not yet available"), gap: t("Gap") }[state];
    }

    function titleAt(ms) {
      for (const span of titles) {
        if (span.end > span.start && ms >= span.start && ms < span.end) return span.title;
      }
      return "";
    }

    function describe(ms) {
      const title = titleAt(ms);
      const vars = { time: timeText(ms), state: stateText(stateAt(data, ms)), title };
      return title ? t("{time}, {state}, {title}", vars) : t("{time}, {state}", vars);
    }

    const clamp = (ms) => Math.min(Math.max(ms, data.start), data.end);

    function measure() {
      width = Math.max(0, Math.round(bar.clientWidth || (bar.getBoundingClientRect ? bar.getBoundingClientRect().width : 0) || 0));
      return width || 600;
    }

    function laneLayout() {
      const lanes = [{ key: "recording", height: LANE.recording, label: t("Recording") },
        { key: "titles", height: LANE.titles, label: t("Titles") }];
      if (data && data.programmes.length) lanes.push({ key: "programmes", height: LANE.programmes, label: t("Programme guide") });
      let y = 0;
      for (const lane of lanes) { lane.y = y; y += lane.height + LANE.spacing; }
      return { lanes, axis: y, height: y + LANE.axis };
    }

    // ---- Drawing ----

    function drawDefs(parent) {
      const defs = node("defs", {}, parent);
      const hatch = node("pattern", { id: "tl-hatch", width: 6, height: 6, patternUnits: "userSpaceOnUse", patternTransform: "rotate(45)" }, defs);
      node("rect", { width: 6, height: 6 }, hatch, "tl-gap-bg");
      node("line", { x1: 0, y1: 0, x2: 0, y2: 6 }, hatch, "tl-gap-line");
      const stripes = node("pattern", { id: "tl-stripes", width: 8, height: 8, patternUnits: "userSpaceOnUse", patternTransform: "rotate(-45)" }, defs);
      node("rect", { width: 8, height: 8 }, stripes, "tl-stripe-bg");
      node("rect", { width: 4, height: 8 }, stripes, "tl-stripe");
    }

    function rect(parent, scale, start, end, y, height, className) {
      const from = Math.max(start, view.start);
      const to = Math.min(end, view.end);
      if (to < from || (to === from && end > start)) return null;
      const x = scale.x(from);
      const w = Math.max(1, scale.x(to) - x);
      return node("rect", { x: x.toFixed(2), y, width: w.toFixed(2), height }, parent, className);
    }

    function label(parent, text, x, y, maxWidth, className) {
      const chars = Math.floor((maxWidth - 8) / 7);
      if (chars < 4) return;
      const shown = text.length > chars ? text.slice(0, chars - 1) + "…" : text;
      const element = node("text", { x: (x + 4).toFixed(2), y }, parent, className);
      element.textContent = shown;
    }

    function render() {
      if (!data) return;
      const w = measure();
      const scale = scaleOf(view.start, view.end, w);
      const layout = laneLayout();
      svg.setAttribute("width", w);
      svg.setAttribute("height", layout.height);
      svg.setAttribute("viewBox", `0 0 ${w} ${layout.height}`);
      svg.replaceChildren();
      drawDefs(svg);
      const lane = Object.fromEntries(layout.lanes.map((item) => [item.key, item]));
      // Recording lane.
      const recording = node("g", {}, svg, "tl-lane");
      for (const gap of data.gaps) rect(recording, scale, gap.start, gap.end, lane.recording.y, LANE.recording, "tl-gap");
      if (data.pending) rect(recording, scale, data.pending.start, data.pending.end, lane.recording.y, LANE.recording, "tl-pending");
      for (const band of data.bands) {
        rect(recording, scale, band.start, band.end, lane.recording.y, LANE.recording, band.salvaged ? "tl-band salvaged" : "tl-band");
      }
      // Titles lane.
      const titleLane = node("g", {}, svg, "tl-lane");
      titles.forEach((span, index) => {
        if (!span.title) return;
        if (span.end <= span.start) {
          if (span.start < view.start || span.start > view.end) return;
          const x = scale.x(span.start).toFixed(2);
          node("line", { x1: x, x2: x, y1: lane.titles.y, y2: lane.titles.y + LANE.titles }, titleLane, "tl-title-tick");
          return;
        }
        const shape = rect(titleLane, scale, span.start, span.end, lane.titles.y, LANE.titles, index % 2 ? "tl-title alt" : "tl-title");
        if (shape) {
          const x = Math.max(0, scale.x(span.start));
          label(titleLane, span.title, x, lane.titles.y + 15, Math.min(w, scale.x(span.end)) - x, "tl-title-label");
        }
      });
      // Programme guide lane (filled in by the EPG feature).
      if (lane.programmes) {
        const programmeLane = node("g", {}, svg, "tl-lane");
        for (const programme of data.programmes) {
          const kind = "tl-programme" + (programme.observed ? " observed" : "") + (programme.partial ? " partial" : "");
          const shape = rect(programmeLane, scale, programme.start, programme.end, lane.programmes.y, LANE.programmes, kind);
          if (shape) {
            const x = Math.max(0, scale.x(programme.start));
            label(programmeLane, programme.title, x, lane.programmes.y + 15, Math.min(w, scale.x(programme.end)) - x, "tl-programme-label");
          }
        }
      }
      for (const item of layout.lanes) {
        const text = node("text", { x: w - 4, y: item.y + 11, "text-anchor": "end" }, svg, "tl-lane-label");
        text.textContent = item.label;
      }
      // Axis.
      const axis = node("g", {}, svg, "tl-axis");
      node("line", { x1: 0, x2: w, y1: layout.axis, y2: layout.axis }, axis, "tl-tick");
      for (const tick of ticks(view.start, view.end, tickInterval(view.end - view.start, w), zone)) {
        const x = scale.x(tick.ms);
        node("line", { x1: x.toFixed(2), x2: x.toFixed(2), y1: layout.axis, y2: layout.axis + 4 }, axis, "tl-tick");
        const text = node("text", { x: x.toFixed(2), y: layout.axis + 15, "text-anchor": x < 12 ? "start" : x > w - 12 ? "end" : "middle" }, axis, "tl-tick-label");
        text.textContent = tick.label;
      }
      // Selection, keyboard cursor and playback position.
      const marks = node("g", {}, svg, "tl-marks");
      const shown = drag && drag.active ? drag.selection : selection;
      if (shown) {
        rect(marks, scale, shown.start, shown.end, 0, layout.axis, "tl-sel");
        for (const edge of [shown.start, shown.end]) {
          if (edge >= view.start && edge <= view.end) node("rect", { x: (scale.x(edge) - 3).toFixed(2), y: 0, width: 6, height: layout.axis }, marks, "tl-handle");
        }
      } else if (pendingStart !== null && pendingStart >= view.start && pendingStart <= view.end) {
        node("rect", { x: (scale.x(pendingStart) - 3).toFixed(2), y: 0, width: 6, height: layout.axis }, marks, "tl-handle");
      }
      if (cursor !== null && cursor >= view.start && cursor <= view.end) {
        const x = scale.x(cursor).toFixed(2);
        node("line", { x1: x, x2: x, y1: 0, y2: layout.axis }, marks, "tl-cursor");
      }
      playheadLine = node("line", { x1: -10, x2: -10, y1: 0, y2: layout.axis }, marks, "tl-playhead");
      placePlayhead();
      renderOverview();
      updateAria();
      updateControls();
    }

    function placePlayhead() {
      if (!playheadLine || !data) return;
      const visible = playhead !== null && playhead >= view.start && playhead <= view.end;
      const x = visible ? scaleOf(view.start, view.end, width || 600).x(playhead).toFixed(2) : -10;
      playheadLine.setAttribute("x1", x);
      playheadLine.setAttribute("x2", x);
      // The bar shows what overflows it, so an unused line is not drawn.
      playheadLine.setAttribute("visibility", visible ? "visible" : "hidden");
    }

    function renderOverview() {
      if (!overview) return;
      overview.replaceChildren();
      const zoomed = zoom > 0;
      // SVG elements have no hidden property; the attribute is what counts.
      overview.toggleAttribute("hidden", !zoomed);
      if (!zoomed) return;
      const w = width || 600;
      const scale = scaleOf(data.start, data.end, w);
      overview.setAttribute("width", w);
      overview.setAttribute("height", 14);
      overview.setAttribute("viewBox", `0 0 ${w} 14`);
      const full = { start: view.start, end: view.end };
      view = { start: data.start, end: data.end };
      for (const gap of data.gaps) rect(overview, scale, gap.start, gap.end, 0, 14, "tl-gap");
      for (const band of data.bands) rect(overview, scale, band.start, band.end, 0, 14, band.salvaged ? "tl-band salvaged" : "tl-band");
      view = full;
      const x = scale.x(view.start);
      node("rect", { x: x.toFixed(2), y: 0.5, width: Math.max(2, scale.x(view.end) - x).toFixed(2), height: 13 }, overview, "tl-viewport");
    }

    function updateAria() {
      bar.setAttribute("aria-valuemin", "0");
      bar.setAttribute("aria-valuemax", String(Math.round((data.end - data.start) / SECOND)));
      const at = cursor !== null ? cursor : data.start;
      bar.setAttribute("aria-valuenow", String(Math.round((at - data.start) / SECOND)));
      bar.setAttribute("aria-valuetext", describe(at));
    }

    function updateControls() {
      const set = (id, disabled) => { const button = el(id); if (button) button.disabled = disabled; };
      set("tl-zoom-in", !data || zoom >= levels.length - 1);
      set("tl-zoom-out", !data || zoom === 0);
      set("tl-whole", !data || zoom === 0);
      set("tl-earlier", !data || view.start <= data.start);
      set("tl-later", !data || view.end >= data.end);
    }

    function updateSummary() {
      const summary = el("tl-summary");
      if (!summary || !data) return;
      if (!data.bands.length) { summary.textContent = t("No recordings in this period."); return; }
      const gaps = data.gaps.filter((gap) => !(data.pending && gap.start >= data.pending.start)).length;
      summary.textContent = t("Recorded {recorded} of {window}; {gaps} gaps; {salvaged} salvaged parts.", {
        recorded: formatDuration(data.recordedMs, t), window: formatDuration(data.end - data.start, t), gaps,
        salvaged: data.bands.filter((band) => band.salvaged).length });
    }

    function updateSelectionText() {
      const out = el("tl-selection");
      if (!out) return;
      if (!selection || !data) { out.textContent = ""; return; }
      const parts = [t("Selection: {start} – {end} ({duration})", { start: timeText(selection.start), end: timeText(selection.end),
        duration: formatDuration(selection.end - selection.start, t) })];
      if (rangeHasGap(data.gaps, selection.start, selection.end)) parts.push(t("The selection contains a gap; a clip cannot be made across it."));
      if (selection.end - selection.start > CLIP_LIMIT) parts.push(t("A clip can be at most 12 hours long."));
      out.textContent = parts.join(" ");
    }

    // ---- View ----

    function setView(center, span) {
      const total = data.end - data.start;
      span = Math.min(span, total);
      let start = center - span / 2;
      start = Math.min(Math.max(start, data.start), data.end - span);
      view = { start, end: start + span };
    }

    function zoomCenter() {
      if (cursor !== null && doc.activeElement === bar) return cursor;
      if (playhead !== null && playhead >= data.start && playhead <= data.end) return playhead;
      if (selection) return (selection.start + selection.end) / 2;
      return (data.start + data.end) / 2;
    }

    function setZoom(index) {
      if (!data) return;
      zoom = Math.min(Math.max(index, 0), levels.length - 1);
      setView(zoom === 0 ? (data.start + data.end) / 2 : zoomCenter(), levels[zoom]);
      render();
    }

    function pan(direction) {
      if (!data) return;
      const span = view.end - view.start;
      setView((view.start + view.end) / 2 + (direction * span) / 2, span);
      render();
    }

    // reveal pans the view so ms is visible.
    function reveal(ms) {
      if (!data || (ms >= view.start && ms <= view.end)) return false;
      setView(ms, view.end - view.start);
      return true;
    }

    // ---- Actions ----

    function moveCursor(ms) {
      if (!data) return;
      cursor = clamp(ms);
      cursorUsed = true;
      reveal(cursor);
      render();
    }

    function actionTime() {
      if (cursorUsed && cursor !== null) return cursor;
      if (playhead !== null && data && playhead >= data.start && playhead <= data.end) return playhead;
      return cursor !== null ? cursor : data.start;
    }

    function play(ms) {
      if (!data) return;
      const state = stateAt(data, ms);
      if (state === "pending") { onNotice(t("This part is still being recorded and is not available yet.")); return; }
      if (state === "gap") {
        const next = nextRecorded(data.bands, ms);
        if (next === null) { onNotice(t("No audio at this time")); return; }
        onNotice(t("No audio at this time; playing from the next recording."));
        ms = next;
      }
      onPlay(ms);
    }

    function commitSelection(start, end) {
      if (!(end > start)) return;
      selection = { start, end };
      pendingStart = null;
      updateSelectionText();
      render();
      onSelect(start, end, data.gaps);
    }

    function setStart(ms) {
      if (selection && ms < selection.end) { commitSelection(ms, selection.end); return; }
      selection = null;
      pendingStart = ms;
      updateSelectionText();
      render();
    }

    function setEnd(ms) {
      if (pendingStart !== null && ms !== pendingStart) {
        commitSelection(Math.min(pendingStart, ms), Math.max(pendingStart, ms));
      } else if (selection && ms > selection.start) {
        commitSelection(selection.start, ms);
      }
    }

    function changeNear(ms, direction) {
      const points = changePoints.filter((p) => (direction > 0 ? p > ms + 1 : p < ms - 1));
      if (!points.length) return direction > 0 ? data.end : data.start;
      return direction > 0 ? points[0] : points[points.length - 1];
    }

    function rebuildChangePoints() {
      const points = new Set();
      for (const list of [data.bands, data.gaps, data.programmes]) {
        for (const item of list) { points.add(item.start); points.add(item.end); }
      }
      for (const span of titles) points.add(span.start);
      changePoints = Array.from(points).filter((p) => p >= data.start && p <= data.end).sort((a, b) => a - b);
    }

    // ---- Pointer ----

    function msAtEvent(event) {
      const box = bar.getBoundingClientRect();
      const x = Math.min(Math.max(event.clientX - box.left, 0), box.width || width);
      return { x, ms: scaleOf(view.start, view.end, box.width || width || 600).ms(x) };
    }

    function snapped(ms, event) {
      if (event.shiftKey) return clamp(ms);
      const tolerance = (SNAP_PX * (view.end - view.start)) / Math.max(1, width || 600);
      return clamp(snapTime(ms, changePoints, tolerance));
    }

    function showTip(event) {
      if (!data || !tip) return;
      const at = msAtEvent(event);
      tip.textContent = describe(at.ms);
      tip.hidden = false;
      tip.style.left = `${Math.round(Math.min(Math.max(at.x, 0), Math.max(0, (width || 600) - 160)))}px`;
    }

    function hideTip() { if (tip) tip.hidden = true; }

    function onPointerDown(event) {
      if (!data || event.button !== 0) return;
      const at = msAtEvent(event);
      let mode = "new";
      if (selection) {
        const scale = scaleOf(view.start, view.end, width || 600);
        if (Math.abs(scale.x(selection.start) - at.x) <= SNAP_PX) mode = "start";
        else if (Math.abs(scale.x(selection.end) - at.x) <= SNAP_PX) mode = "end";
      }
      drag = { x: at.x, ms: at.ms, mode, active: false, selection: null, pointer: event.pointerId };
      if (bar.setPointerCapture && event.pointerId !== undefined) {
        try { bar.setPointerCapture(event.pointerId); } catch { /* not capturable */ }
      }
    }

    function onPointerMove(event) {
      if (!drag) { showTip(event); return; }
      const at = msAtEvent(event);
      if (!drag.active && Math.abs(at.x - drag.x) < CLICK_PX) return;
      drag.active = true;
      hideTip();
      const ms = snapped(at.ms, event);
      if (drag.mode === "start") drag.selection = { start: Math.min(ms, selection.end), end: Math.max(ms, selection.end) };
      else if (drag.mode === "end") drag.selection = { start: Math.min(ms, selection.start), end: Math.max(ms, selection.start) };
      else {
        const from = snapped(drag.ms, event);
        drag.selection = { start: Math.min(from, ms), end: Math.max(from, ms) };
      }
      render();
    }

    function onPointerUp(event) {
      if (!drag) return;
      const current = drag;
      drag = null;
      if (bar.releasePointerCapture && current.pointer !== undefined) {
        try { bar.releasePointerCapture(current.pointer); } catch { /* already released */ }
      }
      if (!current.active) {
        cursor = clamp(current.ms);
        cursorUsed = true;
        render();
        play(cursor);
        return;
      }
      if (current.selection && current.selection.end > current.selection.start) commitSelection(current.selection.start, current.selection.end);
      else render();
    }

    function cancelDrag() {
      if (!drag) return false;
      drag = null;
      render();
      return true;
    }

    // ---- Keyboard ----

    function onKeyDown(event) {
      if (!data || event.ctrlKey || event.metaKey || event.altKey) return;
      const span = view.end - view.start;
      const at = cursor !== null ? cursor : actionTime();
      let handled = true;
      switch (event.key) {
        case "ArrowLeft": case "ArrowDown": moveCursor(at - keyStep(span) * (event.shiftKey ? 10 : 1)); break;
        case "ArrowRight": case "ArrowUp": moveCursor(at + keyStep(span) * (event.shiftKey ? 10 : 1)); break;
        case "PageUp": moveCursor(at + span / 12); break;
        case "PageDown": moveCursor(at - span / 12); break;
        case "Home": moveCursor(data.start); break;
        case "End": moveCursor(data.end); break;
        case "Enter": case " ": play(at); break;
        case "s": case "S": moveCursor(at); setStart(cursor); break;
        case "e": case "E": moveCursor(at); setEnd(cursor); break;
        case "+": case "=": setZoom(zoom + 1); break;
        case "-": case "_": setZoom(zoom - 1); break;
        case "0": setZoom(0); break;
        case "[": moveCursor(changeNear(at, -1)); break;
        case "]": moveCursor(changeNear(at, 1)); break;
        case "Escape":
          if (!cancelDrag()) {
            if (pendingStart !== null) { pendingStart = null; render(); } else handled = false;
          }
          break;
        default: handled = false;
      }
      if (handled) event.preventDefault();
    }

    function onFocus() {
      if (!data) return;
      if (cursor === null) cursor = actionTime();
      cursorUsed = true;
      reveal(cursor);
      render();
    }

    // ---- Wiring ----

    const buttons = {
      "tl-zoom-in": () => setZoom(zoom + 1),
      "tl-zoom-out": () => setZoom(zoom - 1),
      "tl-whole": () => setZoom(0),
      "tl-earlier": () => pan(-1),
      "tl-later": () => pan(1),
      "tl-prev": () => moveCursor(changeNear(actionTime(), -1)),
      "tl-next": () => moveCursor(changeNear(actionTime(), 1)),
      "tl-play": () => play(actionTime()),
      "tl-set-start": () => { const at = actionTime(); cursor = at; setStart(at); },
      "tl-set-end": () => { const at = actionTime(); cursor = at; setEnd(at); },
      "tl-clear": () => { selection = null; pendingStart = null; updateSelectionText(); render(); },
    };
    for (const [id, fn] of Object.entries(buttons)) {
      const button = el(id);
      if (button) listen(button, "click", () => { if (data) fn(); });
    }
    listen(bar, "pointerdown", onPointerDown);
    listen(bar, "pointermove", onPointerMove);
    listen(bar, "pointerup", onPointerUp);
    listen(bar, "pointercancel", cancelDrag);
    listen(bar, "pointerleave", () => { if (!drag) hideTip(); });
    listen(bar, "keydown", onKeyDown);
    listen(bar, "focus", onFocus);
    if (overview) {
      listen(overview, "click", (event) => {
        if (!data || zoom === 0) return;
        const box = overview.getBoundingClientRect();
        const ms = scaleOf(data.start, data.end, box.width || width || 600).ms(event.clientX - box.left);
        setView(ms, view.end - view.start);
        render();
      });
    }
    let observer = null;
    if (typeof ResizeObserver === "function") {
      let lastWidth = -1;
      observer = new ResizeObserver(() => {
        const now = Math.round(bar.clientWidth || 0);
        if (now !== lastWidth) { lastWidth = now; render(); }
      });
      observer.observe(bar);
    } else if (typeof window !== "undefined" && window.addEventListener) {
      listen(window, "resize", () => render());
    }

    const raf = typeof requestAnimationFrame === "function" ? requestAnimationFrame : (fn) => setTimeout(fn, 16);

    return {
      load(response) {
        if (!response || !response.window) { this.clear(); return; }
        const next = normalize(response);
        if (!Number.isFinite(next.start) || !Number.isFinite(next.end) || next.end <= next.start) { this.clear(); return; }
        const sameWindow = data && data.start === next.start && data.end === next.end;
        data = next;
        titles = titleSpans(data.tracks, data.trackBefore, data.coverage, data.start, data.end);
        rebuildChangePoints();
        levels = zoomLevels(data.end - data.start);
        if (sameWindow) {
          zoom = Math.min(zoom, levels.length - 1);
          setView((view.start + view.end) / 2, levels[zoom]);
        } else {
          zoom = 0;
          view = { start: data.start, end: data.end };
          cursor = null;
          cursorUsed = false;
          pendingStart = null;
          if (selection && (selection.start < data.start || selection.end > data.end)) selection = null;
        }
        updateSummary();
        updateSelectionText();
        render();
      },
      clear() {
        data = null;
        selection = null;
        pendingStart = null;
        cursor = null;
        cursorUsed = false;
        playhead = null;
        drag = null;
        titles = [];
        changePoints = [];
        svg.replaceChildren();
        if (overview) { overview.replaceChildren(); overview.toggleAttribute("hidden", true); }
        hideTip();
        for (const id of ["tl-summary", "tl-selection"]) { const out = el(id); if (out) out.textContent = ""; }
        bar.setAttribute("aria-valuemax", "0");
        bar.setAttribute("aria-valuenow", "0");
        bar.removeAttribute("aria-valuetext");
        updateControls();
      },
      setPlayhead(ms) {
        playhead = Number.isFinite(ms) ? ms : null;
        if (!data) return;
        if (playhead !== null && !drag && zoom > 0 && (playhead < view.start || playhead > view.end) &&
            playhead >= data.start && playhead <= data.end) {
          reveal(playhead);
          render();
          return;
        }
        if (frame) return;
        frame = raf(() => { frame = 0; placePlayhead(); });
      },
      setSelection(startMs, endMs) {
        selection = Number.isFinite(startMs) && Number.isFinite(endMs) && endMs > startMs ? { start: startMs, end: endMs } : null;
        if (selection) pendingStart = null;
        updateSelectionText();
        render();
      },
      getSelection() { return selection ? { start: selection.start, end: selection.end } : null; },
      setCursor(ms) {
        if (!data || !Number.isFinite(ms)) return;
        moveCursor(ms);
      },
      // playFrom plays from ms like a click there. It returns false when no
      // day is loaded.
      playFrom(ms) {
        if (!data || !Number.isFinite(ms)) return false;
        moveCursor(ms);
        play(ms);
        return true;
      },
      setTimeZone(name) {
        const next = name || "UTC";
        if (next === zone) return;
        try { new Intl.DateTimeFormat("en", { timeZone: next }); } catch { return; }
        zone = next;
        setFormats();
        updateSelectionText();
        render();
      },
      wantsLiveReload() {
        return Boolean(data) && data.end > data.now;
      },
      destroy() {
        for (const remove of listeners.splice(0)) remove();
        if (observer) observer.disconnect();
        this.clear();
      },
    };
  }

  const OasaTimeline = { createTimeline, helpers };
  if (typeof window !== "undefined") window.OasaTimeline = OasaTimeline;
  if (typeof module !== "undefined") module.exports = OasaTimeline;
})();
