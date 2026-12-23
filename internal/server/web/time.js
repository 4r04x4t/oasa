"use strict";

// Pure time zone helpers for the web interface (window.OasaTime). They use
// the browser's own time zone database (Intl) and never the viewer's local
// zone. They return reason codes, never visible text: app.js translates.
// Wall times are "YYYY-MM-DDTHH:MM[:SS[.mmm]]" strings as used by
// datetime-local inputs; instants are milliseconds since the epoch.
(() => {
  const formats = new Map();

  function format(zone) {
    let f = formats.get(zone);
    if (!f) {
      f = new Intl.DateTimeFormat("en-US", { timeZone: zone, hourCycle: "h23", year: "numeric", month: "2-digit",
        day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit" });
      formats.set(zone, f);
    }
    return f;
  }

  function supported(zone) {
    if (typeof zone !== "string" || zone === "") return false;
    try { format(zone); return true; } catch { return false; }
  }

  function zones() {
    let list = [];
    try { list = typeof Intl.supportedValuesOf === "function" ? Intl.supportedValuesOf("timeZone") : []; } catch { list = []; }
    return list.includes("UTC") ? list.slice() : ["UTC", ...list];
  }

  // parts returns the wall clock of ms in zone as numbers (milliseconds
  // excluded).
  function parts(ms, zone) {
    const out = {};
    for (const part of format(zone).formatToParts(new Date(ms))) {
      if (part.type !== "literal") out[part.type] = Number(part.value);
    }
    if (out.hour === 24) out.hour = 0;
    return out;
  }

  // offsetMinutes is the zone's offset from UTC at instant ms.
  function offsetMinutes(ms, zone) {
    const whole = Math.floor(ms / 1000) * 1000;
    const p = parts(whole, zone);
    const asUTC = Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second);
    return Math.round((asUTC - whole) / 60000);
  }

  const pad = (n, width = 2) => String(Math.abs(n)).padStart(width, "0");

  // offsetLabel writes "UTC+01:00"; numeric offsets read the same in every
  // browser, unlike abbreviations.
  function offsetLabel(minutes) {
    const sign = minutes < 0 ? "-" : "+";
    return `UTC${sign}${pad(Math.trunc(Math.abs(minutes) / 60))}:${pad(Math.abs(minutes) % 60)}`;
  }

  // firstMs is the first whole millisecond at or after an ISO instant.
  // Date.parse cuts the rest off, which for the start of a recording is a
  // moment before its audio.
  function firstMs(iso) {
    return Date.parse(iso) + (/\.\d{3}\d*[1-9]/.test(iso) ? 1 : 0);
  }

  // wall returns ms as "YYYY-MM-DDTHH:MM:SS.mmm" in zone. A fraction of a
  // millisecond is cut off: datetime-local inputs refuse more digits.
  function wall(ms, zone) {
    ms = Math.floor(ms);
    const p = parts(ms, zone);
    const millis = ((ms % 1000) + 1000) % 1000;
    return `${pad(p.year, 4)}-${pad(p.month)}-${pad(p.day)}T${pad(p.hour)}:${pad(p.minute)}:${pad(p.second)}.${pad(millis, 3)}`;
  }

  const wallPattern = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{1,3})\d*)?)?$/;

  // toUTC converts a wall time in zone to an ISO instant. Like the server,
  // it takes the candidates guess − offset(guess ± 24h and guess) and keeps
  // those whose wall clock in zone equals the input: none means the time was
  // skipped by a clock change, two that it occurred twice. It never guesses.
  function toUTC(value, zone) {
    if (!supported(zone)) return { ok: false, reason: "zone" };
    const m = wallPattern.exec(String(value || "").trim());
    if (!m) return { ok: false, reason: "invalid" };
    const [year, month, day, hour, minute] = m.slice(1, 6).map(Number);
    const second = m[6] ? Number(m[6]) : 0;
    const millis = m[7] ? Number(m[7].padEnd(3, "0")) : 0;
    const guess = Date.UTC(year, month - 1, day, hour, minute, second, millis);
    if (Number.isNaN(guess) || month < 1 || month > 12 || hour > 23 || minute > 59 || second > 59) return { ok: false, reason: "invalid" };
    const check = new Date(guess);
    if (check.getUTCFullYear() !== year || check.getUTCMonth() !== month - 1 || check.getUTCDate() !== day) return { ok: false, reason: "invalid" };
    const found = [];
    for (const probe of [guess - 86400000, guess, guess + 86400000]) {
      const candidate = guess - offsetMinutes(probe, zone) * 60000;
      const p = parts(candidate, zone);
      if (p.year === year && p.month === month && p.day === day && p.hour === hour && p.minute === minute && p.second === second &&
          !found.includes(candidate)) found.push(candidate);
    }
    if (found.length === 0) return { ok: false, reason: "nonexistent" };
    if (found.length > 1) return { ok: false, reason: "ambiguous" };
    return { ok: true, iso: new Date(found[0]).toISOString() };
  }

  // stamp shows ms in zone with its offset: "2026-03-01 14:00:05 UTC+01:00",
  // or "… UTC" for UTC.
  function stamp(ms, zone, seconds) {
    const text = wall(ms, zone).replace("T", " ").slice(0, seconds === false ? 16 : 19);
    return zone === "UTC" ? `${text} UTC` : `${text} ${offsetLabel(offsetMinutes(ms, zone))}`;
  }

  // range shows a time range in zone; the end date is repeated only when it
  // differs, and each end carries its own offset when it changes in between.
  function range(startMs, endMs, zone) {
    const a = wall(startMs, zone).replace("T", " ").slice(0, 19);
    const b = wall(endMs, zone).replace("T", " ").slice(0, 19);
    const end = a.slice(0, 10) === b.slice(0, 10) ? b.slice(11) : b;
    if (zone === "UTC") return `${a} – ${end} UTC`;
    const from = offsetLabel(offsetMinutes(startMs, zone));
    const to = offsetLabel(offsetMinutes(endMs, zone));
    return from === to ? `${a} – ${end} ${to}` : `${a} ${from} – ${end} ${to}`;
  }

  const OasaTime = { supported, zones, offsetMinutes, offsetLabel, firstMs, wall, toUTC, stamp, range };
  if (typeof window !== "undefined") window.OasaTime = OasaTime;
  if (typeof module !== "undefined") module.exports = OasaTime;
})();
