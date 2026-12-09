package recorder

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfilesEncodeChannels(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	for _, test := range []struct {
		profile  Profile
		channels string
	}{
		{Music64, "2"}, {Music96, "2"}, {Music128, "2"},
		{Speech24, "1"}, {Speech32, "1"},
	} {
		t.Run(string(test.profile), func(t *testing.T) {
			encoding, ext, err := test.profile.Encoding("")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "output"+ext)
			args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "aevalsrc=sin(2*PI*440*t)|sin(2*PI*880*t):s=48000:d=0.25"}
			args = append(args, encoding...)
			args = append(args, path)
			if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("encode: %v: %s", err, out)
			}
			out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name,channels", "-of", "csv=p=0", path).Output()
			if err != nil || strings.TrimSpace(string(out)) != "opus,"+test.channels {
				t.Fatalf("unexpected audio: %q, %v", out, err)
			}
		})
	}
}

func TestCopyRejectsUnknownCodec(t *testing.T) {
	args, ext, err := Copy.Encoding("mp3")
	if err != nil || ext != ".mp3" || strings.Join(args, " ") != "-c:a copy" {
		t.Fatalf("copy profile: %q %q %v", args, ext, err)
	}
	if _, _, err := Copy.Encoding("unknown"); err == nil {
		t.Fatal("unknown source codec accepted")
	}
}
