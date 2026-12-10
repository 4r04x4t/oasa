package recorder

import (
	"slices"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/archive"
)

// OASA_FFMPEG_THREADS reaches recorders that transcode (Opus, FLAC), and
// never those that copy the stream.
func TestFFmpegThreadsApplyToTranscodingRecorders(t *testing.T) {
	archive.SetFFmpegThreads(2)
	defer archive.SetFFmpegThreads(0)
	threads := func(args []string) bool {
		i := slices.Index(args, "-threads")
		return i >= 0 && i+1 < len(args) && args[i+1] == "2"
	}
	opus, err := Efficient.Plan(SourceInfo{Codec: "mp3", BitRate: 128000, Channels: 2})
	if err != nil || !threads(opus.Args) {
		t.Fatalf("opus: %v %q", err, opus.Args)
	}
	flac, err := Lossless.Plan(SourceInfo{Codec: "pcm_s16le", Channels: 2})
	if err != nil || flac.Ext != ".flac" || !threads(flac.Args) {
		t.Fatalf("flac: %v %q", err, flac.Args)
	}
	copied, err := Copy.Plan(SourceInfo{Codec: "mp3", Channels: 2})
	if err != nil || slices.Contains(copied.Args, "-threads") {
		t.Fatalf("copy: %v %q", err, copied.Args)
	}
	archive.SetFFmpegThreads(0)
	if again, _ := Efficient.Plan(SourceInfo{Codec: "mp3", BitRate: 128000, Channels: 2}); strings.Contains(strings.Join(again.Args, " "), "-threads") {
		t.Fatalf("0 must leave the option out: %q", again.Args)
	}
}
