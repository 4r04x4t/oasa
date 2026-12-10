package archive

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestTagFileFLACAndMP3(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	ctx := context.Background()
	dir := t.TempDir()
	tags := Tags{Title: "Test Radio – 2026-03-01 (UTC)", Station: "Test Radio", Date: "2026-03-01", Location: "Budapest, HU",
		SourceURL: "https://radio.example/live"}
	for _, c := range []struct{ name, kind string }{{"day.flac", TagsVorbis}, {"day.mp3", TagsID3}} {
		path := filepath.Join(dir, c.name)
		if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=3", path).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
		kind, err := TagFile(ctx, path, tags, "ffmpeg", "ffprobe")
		if err != nil || kind != c.kind {
			t.Fatalf("%s: kind %q, %v", c.name, kind, err)
		}
		got, err := ReadTags(ctx, "ffprobe", path)
		if err != nil {
			t.Fatal(err)
		}
		for key, want := range map[string]string{"artist": "Test Radio", "date": "2026-03-01", "location": "Budapest, HU",
			"source_url": "https://radio.example/live", "comment": "Recorded by OASA"} {
			if got[key] != want {
				t.Fatalf("%s: tag %s = %q, want %q (%v)", c.name, key, got[key], want, got)
			}
		}
		leftovers, _ := filepath.Glob(filepath.Join(dir, ".tag-*"))
		if len(leftovers) != 0 {
			t.Fatalf("temporary files left: %v", leftovers)
		}
	}
	// ADTS AAC and Ogg are left as they are.
	raw := filepath.Join(dir, "day.aac")
	if err := os.WriteFile(raw, []byte("not audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if kind, err := TagFile(ctx, raw, tags, "ffmpeg", "ffprobe"); err != nil || kind != TagsNone {
		t.Fatalf("aac: %q %v", kind, err)
	}
	if TagKind("x.ogg") != TagsNone || TagKind("x.opus") != TagsNone || TagKind("X.FLAC") != TagsVorbis {
		t.Fatal("unexpected tag kinds")
	}
}

func TestTagFileKeepsOriginalOnFailure(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "broken.mp3")
	if err := os.WriteFile(path, []byte("not an mp3 file"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := TagFile(context.Background(), path, Tags{Station: "x"}, "ffmpeg", "ffprobe"); err == nil {
		t.Fatal("a broken file was tagged")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "not an mp3 file" {
		t.Fatalf("original changed: %q %v", data, err)
	}
}
