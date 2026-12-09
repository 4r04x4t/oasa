package recorder

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestMusicProfilesAffectEncodedSize(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	sizes := make([]int64, 0, 2)
	for _, profile := range []Profile{Music64, Music128} {
		encoding, ext, err := profile.Encoding("")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, string(profile)+ext)
		args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=color=white:sample_rate=48000:duration=8:seed=1", "-ac", "2"}
		args = append(args, encoding...)
		args = append(args, path)
		if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("encode %s: %v: %s", profile, err, out)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, info.Size())
	}
	if sizes[1] <= sizes[0]*12/10 {
		t.Fatalf("higher bitrate did not increase size sufficiently: %v", sizes)
	}
}
