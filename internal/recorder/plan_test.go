package recorder

import (
	"strings"
	"testing"
)

func TestProfilePlans(t *testing.T) {
	for _, test := range []struct {
		name     string
		profile  Profile
		info     SourceInfo
		args     string
		ext      string
		decision string
	}{
		{"auto copies mp3", Auto, SourceInfo{Codec: "mp3", BitRate: 320000, Channels: 2}, "-c:a copy", ".mp3", "copy"},
		{"auto keeps flac losslessly", Auto, SourceInfo{Codec: "flac", Channels: 2}, "-af asetpts=N/SR/TB -c:a flac -compression_level 8", ".flac", flacRecode},
		{"copy keeps flac losslessly", Copy, SourceInfo{Codec: "flac", Channels: 2}, "-af asetpts=N/SR/TB -c:a flac -compression_level 8", ".flac", flacRecode},
		{"auto follows source rate when copy is impossible", Auto, SourceInfo{Codec: "mp2", BitRate: 192000, Channels: 2},
			"-c:a libopus -b:a 128k -vbr on -application audio -compression_level 10", ".opus", "opus 128k (source codec mp2 cannot be copied)"},
		{"auto keeps a low source rate", Auto, SourceInfo{Codec: "mp2", BitRate: 64000, Channels: 2},
			"-c:a libopus -b:a 64k -vbr on -application audio -compression_level 10", ".opus", "opus 64k (source codec mp2 cannot be copied)"},
		{"auto mono unknown rate", Auto, SourceInfo{Codec: "pcm_s16le", Channels: 1},
			"-c:a libopus -b:a 48k -vbr on -application audio -compression_level 10 -ac 1", ".opus", "opus 48k (source codec pcm_s16le cannot be copied)"},
		{"auto downmixes surround", Auto, SourceInfo{Codec: "ac3", BitRate: 448000, Channels: 6},
			"-c:a libopus -b:a 128k -vbr on -application audio -compression_level 10 -ac 2", ".opus", "opus 128k (source codec ac3 cannot be copied)"},
		{"compact copies normal rate", AutoCompact, SourceInfo{Codec: "aac", BitRate: 128000, Channels: 2}, "-c:a copy", ".aac", "copy"},
		{"compact copies unknown rate", AutoCompact, SourceInfo{Codec: "mp3", Channels: 2}, "-c:a copy", ".mp3", "copy"},
		{"compact shrinks 320k", AutoCompact, SourceInfo{Codec: "mp3", BitRate: 320000, Channels: 2},
			"-c:a libopus -b:a 128k -vbr on -application audio -compression_level 10", ".opus", "opus 128k (compacted high-rate source)"},
		{"compact shrinks flac", AutoCompact, SourceInfo{Codec: "flac", Channels: 2},
			"-af asetpts=N/SR/TB -c:a libopus -b:a 128k -vbr on -application audio -compression_level 10", ".opus", "opus 128k (compacted high-rate source)"},
		{"compact mono threshold", AutoCompact, SourceInfo{Codec: "mp3", BitRate: 128000, Channels: 1},
			"-c:a libopus -b:a 64k -vbr on -application audio -compression_level 10 -ac 1", ".opus", "opus 64k (compacted high-rate source)"},
		{"music profile capped at source", Music128, SourceInfo{Codec: "aac", BitRate: 64000, Channels: 2},
			"-c:a libopus -b:a 64k -vbr on -application audio -compression_level 10", ".opus", "opus 64k (capped at source bit rate)"},
		{"music profile not capped below floor", Music64, SourceInfo{Codec: "aac", BitRate: 24000, Channels: 2},
			"-c:a libopus -b:a 32k -vbr on -application audio -compression_level 10", ".opus", "opus 32k (capped at source bit rate)"},
		{"music profile unknown rate", Music96, SourceInfo{}, "-c:a libopus -b:a 96k -vbr on -application audio -compression_level 10", ".opus", "opus 96k"},
		{"music profile keeps mono source", Music96, SourceInfo{Codec: "mp3", BitRate: 128000, Channels: 1},
			"-c:a libopus -b:a 96k -vbr on -application audio -compression_level 10", ".opus", "opus 96k"},
		{"speech profile", Speech32, SourceInfo{Codec: "mp3", BitRate: 128000, Channels: 2},
			"-c:a libopus -b:a 32k -vbr on -application audio -compression_level 10 -ac 1", ".opus", "opus 32k"},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, err := test.profile.Plan(test.info)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(plan.Args, " "); got != test.args || plan.Ext != test.ext || plan.Decision != test.decision {
				t.Fatalf("got %q %q %q", got, plan.Ext, plan.Decision)
			}
		})
	}
	for _, profile := range []Profile{Copy, Auto, AutoCompact} {
		if _, err := profile.Plan(SourceInfo{}); err == nil {
			t.Errorf("%s accepted an unprobed source", profile)
		}
	}
	if _, err := Copy.Plan(SourceInfo{Codec: "mp2"}); err == nil {
		t.Error("copy accepted a codec it cannot store")
	}
	if _, err := Profile("nonexistent").Plan(SourceInfo{Codec: "mp3"}); err == nil {
		t.Error("unknown profile accepted")
	}
}

func TestLegacyAACUsesInterruptionSafeContainer(t *testing.T) {
	_, ext, err := LegacyEncoding("transcode", "aac", "96k", "")
	if err != nil || ext != ".aac" {
		t.Fatalf("legacy aac: %q %v", ext, err)
	}
}

func TestParseProbe(t *testing.T) {
	info, err := parseProbe([]byte(`{"streams":[{"codec_name":"mp3","sample_rate":"44100","channels":2,"bit_rate":"128000"}],"format":{"bit_rate":"130000"}}`))
	if err != nil || info != (SourceInfo{Codec: "mp3", BitRate: 128000, Channels: 2, SampleRate: 44100}) {
		t.Fatalf("info=%+v err=%v", info, err)
	}
	// Live streams often lack a stream bit rate; the container value is used.
	info, err = parseProbe([]byte(`{"streams":[{"codec_name":"aac","sample_rate":"48000","channels":1}],"format":{"bit_rate":"64000"}}`))
	if err != nil || info.BitRate != 64000 || info.Channels != 1 {
		t.Fatalf("info=%+v err=%v", info, err)
	}
	info, err = parseProbe([]byte(`{"streams":[{"codec_name":"opus","sample_rate":"N/A","channels":99,"bit_rate":"1"}],"format":{}}`))
	if err != nil || info != (SourceInfo{Codec: "opus"}) {
		t.Fatalf("implausible values kept: %+v err=%v", info, err)
	}
	// The AAC profile tells HE-AAC (SBR) and HE-AACv2 apart from AAC LC.
	info, err = parseProbe([]byte(`{"streams":[{"codec_name":"aac","profile":"HE-AACv2","sample_rate":"44100","channels":2}],"format":{"bit_rate":"48000"}}`))
	if err != nil || info.Profile != "HE-AACv2" {
		t.Fatalf("profile not kept: %+v err=%v", info, err)
	}
	info, err = parseProbe([]byte(`{"streams":[{"codec_name":"aac","profile":"<script>","sample_rate":"44100","channels":2}],"format":{}}`))
	if err != nil || info.Profile != "" {
		t.Fatalf("unsafe profile kept: %+v err=%v", info, err)
	}
	for _, bad := range []string{`{}`, `{"streams":[]}`, `{"streams":[{"codec_name":"../x"}]}`, `not json`} {
		if _, err := parseProbe([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// A station whose form says FLAC records in FLAC, whatever its bit rate field
// holds, and a FLAC source keeps the sample clock of the profiles.
func TestStationFormFLACRecordsLossless(t *testing.T) {
	station := Station{Mode: "transcode", Codec: "flac", Bitrate: "96k"}
	for _, source := range []SourceInfo{{Codec: "mp3", BitRate: 128000, Channels: 2}, {Codec: "flac", Channels: 2}, {}} {
		plan, err := station.plan(source, DefaultEffort())
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Join(plan.Args, " ")
		if plan.Ext != ".flac" || !strings.Contains(args, "-c:a flac") || strings.Contains(args, "-b:a") {
			t.Errorf("%q source: %q %s", source.Codec, args, plan.Ext)
		}
		if got := strings.Contains(args, sampleClock); got != (source.Codec == "flac") {
			t.Errorf("%q source: sample clock %v", source.Codec, got)
		}
		lossy := source.Codec == "mp3"
		if got := strings.Contains(args, "-sample_fmt s16"); got != lossy {
			t.Errorf("%q source: 16 bits %v", source.Codec, got)
		}
		if plan.Decision == "copy" || !strings.Contains(plan.Decision, "flac") {
			t.Errorf("%q source: decision %q", source.Codec, plan.Decision)
		}
	}
	if args, ext, err := station.encoding(""); err != nil || ext != ".flac" || len(args) == 0 {
		t.Errorf("without a probe: %v %q %v", args, ext, err)
	}
	if !station.probeUseful() || station.probeRequired() {
		t.Error("the source should be probed when possible, but recording must not depend on it")
	}
}
