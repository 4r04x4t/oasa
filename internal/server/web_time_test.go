package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The browser's time helpers (web/time.js) must agree with the server: same
// conversions, the same refusal of skipped and repeated local times, and no
// dependence on the viewer's own zone.
func TestBrowserTimeHelpers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	source, err := webFiles.ReadFile("web/time.js")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "time.js"), source, 0600); err != nil {
		t.Fatal(err)
	}
	script := `
const assert = require("node:assert/strict");
const T = require(process.argv[1]);
const at = (iso) => Date.parse(iso);
assert.deepEqual(T.toUTC("2026-03-01T14:00", "Europe/Budapest"), { ok: true, iso: "2026-03-01T13:00:00.000Z" });
assert.deepEqual(T.toUTC("2026-07-01T14:00:00", "Europe/Budapest"), { ok: true, iso: "2026-07-01T12:00:00.000Z" });
assert.equal(T.toUTC("2026-03-29T02:30", "Europe/Budapest").reason, "nonexistent");
assert.equal(T.toUTC("2026-10-25T02:30", "Europe/Budapest").reason, "ambiguous");
assert.equal(T.toUTC("2026-10-04T02:15", "Australia/Lord_Howe").reason, "nonexistent");
assert.equal(T.toUTC("2026-03-01T14:00", "America/St_Johns").iso, "2026-03-01T17:30:00.000Z");
assert.equal(T.toUTC("2026-02-30T10:00", "UTC").reason, "invalid");
assert.equal(T.toUTC("2026-03-01T14:00", "Mars/Olympus").reason, "zone");
assert.equal(T.toUTC("2026-03-01T14:00:00.250", "Europe/Budapest").iso, "2026-03-01T13:00:00.250Z");
// Milliseconds survive a round trip.
const ms = at("2026-03-01T13:00:00.123Z");
assert.equal(T.toUTC(T.wall(ms, "Europe/Budapest"), "Europe/Budapest").iso, "2026-03-01T13:00:00.123Z");
assert.equal(T.wall(at("2026-03-01T23:30:00Z"), "Pacific/Kiritimati"), "2026-03-02T13:30:00.000");
// A recorded time has nanoseconds; the milliseconds before it have no audio.
assert.equal(T.firstMs("2026-03-01T13:00:00.123456789Z"), ms + 1);
assert.equal(T.firstMs("2026-03-01T13:00:00.123000001Z"), ms + 1);
assert.equal(T.firstMs("2026-03-01T14:00:00.123+01:00"), ms);
assert.equal(T.firstMs("2026-03-01T13:00:00.1230Z"), ms);
assert.equal(T.firstMs("2026-03-01T13:00:00Z"), ms - 123);
// A pixel of the timeline is rarely a whole millisecond.
assert.equal(T.wall(ms + 0.75, "UTC"), "2026-03-01T13:00:00.123");
assert.equal(T.stamp(at("2026-03-01T13:00:05Z"), "Europe/Budapest", true), "2026-03-01 14:00:05 UTC+01:00");
assert.equal(T.stamp(at("2026-03-01T13:00:05Z"), "UTC", true), "2026-03-01 13:00:05 UTC");
assert.equal(T.range(at("2026-10-25T00:58:00Z"), at("2026-10-25T01:03:00Z"), "Europe/Budapest"),
  "2026-10-25 02:58:00 UTC+02:00 – 02:03:00 UTC+01:00");
assert.equal(T.offsetLabel(T.offsetMinutes(at("2026-03-01T00:00:00Z"), "America/St_Johns")), "UTC-03:30");
assert.equal(T.zones()[0] === "UTC" || T.zones().includes("UTC"), true);
`
	command := exec.Command(node, "-e", script, filepath.Join(dir, "time.js"))
	command.Env = append(os.Environ(), "TZ=America/New_York")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("time.js: %v\n%s", err, out)
	}
}
