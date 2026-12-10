package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Tags are the descriptive tags embedded into day files and clips. Only
// containers that hold tags without re-encoding are tagged: FLAC (Vorbis
// comments) and MP3 (ID3v2.4). Raw ADTS AAC has no tag container, and Ogg
// files are left as recorded.
type Tags struct {
	Title, Station, Date, Location, SourceURL string
}

// Tag kinds stored with a rendered file.
const (
	TagsVorbis = "vorbis"
	TagsID3    = "id3v2.4"
	TagsNone   = "none"
)

// TagKind is the tag format a file with this extension gets, or TagsNone.
func TagKind(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".flac":
		return TagsVorbis
	case ".mp3":
		return TagsID3
	}
	return TagsNone
}

// fields are the FFmpeg metadata keys. FFmpeg writes them as Vorbis
// comments in FLAC and as ID3v2.4 frames (TXXX for unknown keys) in MP3.
func (t Tags) fields() map[string]string {
	fields := map[string]string{"comment": "Recorded by OASA", "encoded_by": "OASA"}
	add := func(key, value string) {
		value = strings.Join(strings.Fields(value), " ")
		if value != "" {
			fields[key] = value
		}
	}
	add("title", t.Title)
	add("artist", t.Station)
	add("album", t.Station)
	add("date", t.Date)
	add("location", t.Location)
	add("source_url", t.SourceURL)
	return fields
}

// TagFile embeds tags into path in place, without re-encoding: FFmpeg
// copies the audio into a temporary file with the tags, the copy is
// probed (same codec, same duration, tags present) and only then renamed
// over the original. It returns the tag kind written, or TagsNone (and no
// error) for formats that are not tagged.
func TagFile(ctx context.Context, path string, tags Tags, ffmpeg, ffprobe string) (string, error) {
	return TagFileAs(ctx, path, filepath.Ext(path), tags, ffmpeg, ffprobe)
}

// TagFileAs is TagFile for a file whose name does not carry its extension
// (a temporary file); ext is the extension of the final file.
func TagFileAs(ctx context.Context, path, ext string, tags Tags, ffmpeg, ffprobe string) (string, error) {
	kind := TagKind("file" + ext)
	if kind == TagsNone {
		return TagsNone, nil
	}
	before, err := probeTags(ctx, ffprobe, path)
	if err != nil {
		return "", err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".tag-*"+ext)
	if err != nil {
		return "", err
	}
	tempName := temp.Name()
	if err := temp.Close(); err != nil {
		os.Remove(tempName)
		return "", err
	}
	defer os.Remove(tempName)
	args := []string{"-nostdin", "-v", "error", "-y", "-i", path, "-map", "0:a:0", "-c", "copy", "-map_metadata", "-1"}
	fields := tags.fields()
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "-metadata", key+"="+fields[key])
	}
	if kind == TagsID3 {
		args = append(args, "-id3v2_version", "4", "-write_id3v1", "0", "-f", "mp3")
	} else {
		args = append(args, "-f", "flac")
	}
	args = append(args, tempName)
	if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("ffmpeg tagging failed: %v: %s", err, strings.TrimSpace(string(output)))
	}
	after, err := probeTags(ctx, ffprobe, tempName)
	if err != nil {
		return "", err
	}
	if after.codec != before.codec || math.Abs(after.duration-before.duration) > math.Max(1, before.duration*0.001) {
		return "", errors.New("the tagged file differs from the original")
	}
	if after.tags["comment"] != fields["comment"] || after.tags["artist"] != fields["artist"] {
		return "", errors.New("the tags were not written")
	}
	if err := syncPath(tempName); err != nil {
		return "", err
	}
	if err := os.Rename(tempName, path); err != nil {
		return "", err
	}
	return kind, nil
}

type probedTags struct {
	codec    string
	duration float64
	tags     map[string]string
}

// ReadTags returns the container tags of a file, with lowercase keys.
func ReadTags(ctx context.Context, ffprobe, path string) (map[string]string, error) {
	probed, err := probeTags(ctx, ffprobe, path)
	return probed.tags, err
}

func probeTags(ctx context.Context, ffprobe, path string) (probedTags, error) {
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name:format=duration:format_tags", "-of", "json", path).Output()
	if err != nil {
		return probedTags{}, errors.New("cannot probe the file to tag")
	}
	var result struct {
		Streams []struct {
			Codec string `json:"codec_name"`
		} `json:"streams"`
		Format struct {
			Duration string            `json:"duration"`
			Tags     map[string]string `json:"tags"`
		} `json:"format"`
	}
	if json.Unmarshal(output, &result) != nil || len(result.Streams) != 1 {
		return probedTags{}, errors.New("the file to tag has no audio stream")
	}
	probed := probedTags{codec: result.Streams[0].Codec, tags: map[string]string{}}
	for key, value := range result.Format.Tags {
		probed.tags[strings.ToLower(key)] = value
	}
	if _, err := fmt.Sscanf(result.Format.Duration, "%g", &probed.duration); err != nil || probed.duration <= 0 {
		if probed.duration, err = packetDuration(ctx, ffprobe, path); err != nil {
			return probedTags{}, err
		}
	}
	return probed, nil
}
