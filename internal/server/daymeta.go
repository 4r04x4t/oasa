package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// Archive indexes, part one: in-file tags and the per-day metadata files.
// Next to every archived day (and every titles-only day) OASA writes
// <base>-tracks.json, a CUE sheet <base>.cue for the audio, and, when the
// programme guide knows programmes of the day, <base>-programmes.json and
// <base>-guide.xmltv. They are day files of kind "meta": they go through
// the same paced queue into the day's item or destination prefix, and a
// changed file is added as a new revision only when its content changed.

// metaKind is the kind of the per-day metadata files.
const metaKind = "meta"

// maxMetaTracks bounds the title changes written per day.
const maxMetaTracks = 20000

// tagArchiveFile embeds the station's tags into a rendered day or clip
// file before it is fingerprinted, and returns the tag format written. It
// returns "" when indexes are off or tagging failed; a failure never
// stops archiving and leaves the file as rendered.
func (s *Server) tagArchiveFile(ctx context.Context, station int64, path, title, date string) string {
	if !s.ArchiveIndexes {
		return ""
	}
	tags, err := s.archiveTags(ctx, station, title, date)
	if err != nil {
		log.Printf("archive tags of station %d: %v", station, err)
		return ""
	}
	kind, err := archive.TagFile(ctx, path, tags, s.FFmpeg, s.FFprobe)
	if err != nil {
		log.Printf("archive tags of station %d (%s): %v", station, filepath.Base(path), err)
		return ""
	}
	return kind
}

// tagClip embeds the station's tags into a finished clip (best effort).
func (s *Server) tagClip(ctx context.Context, station int64, path, ext string, start, end time.Time) {
	if !s.ArchiveIndexes || archive.TagKind("clip"+ext) == archive.TagsNone {
		return
	}
	var name string
	_ = s.DB.QueryRowContext(ctx, `SELECT name FROM stations WHERE id=?`, station).Scan(&name)
	title := fmt.Sprintf("%s – %s – %s (UTC)", name, start.UTC().Format("2006-01-02 15:04:05"), end.UTC().Format("15:04:05"))
	tags, err := s.archiveTags(ctx, station, title, start.UTC().Format(dayLayout))
	if err == nil {
		_, err = archive.TagFileAs(ctx, path, ext, tags, s.FFmpeg, s.FFprobe)
	}
	if err != nil {
		log.Printf("clip tags of station %d: %v", station, err)
	}
}

// archiveTags are the tags of a station's files.
func (s *Server) archiveTags(ctx context.Context, station int64, title, date string) (archive.Tags, error) {
	var name, stream string
	if err := s.DB.QueryRowContext(ctx, `SELECT name,stream_url FROM stations WHERE id=?`, station).Scan(&name, &stream); err != nil {
		return archive.Tags{}, err
	}
	location, err := loadStationLocation(ctx, s.DB, station)
	if err != nil {
		return archive.Tags{}, err
	}
	var place []string
	for _, part := range []string{location.Name, location.Country} {
		if part != "" {
			place = append(place, part)
		}
	}
	return archive.Tags{Title: title, Station: name, Date: date, Location: strings.Join(place, ", "), SourceURL: publicSourceURL(stream)}, nil
}

// publicSourceURL is a stream address without user name, password, query
// or fragment, which may carry credentials or tokens.
func publicSourceURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.User, u.RawQuery, u.Fragment, u.ForceQuery = nil, "", "", false
	return u.String()
}

// tagsNotesLine is the notes line about embedded tags, or "" when the
// file was rendered without tagging (older days stay byte-identical).
func tagsNotesLine(kind string) string {
	switch kind {
	case archive.TagsVorbis:
		return "Embedded tags: Vorbis comments (station, date, location, source address, \"Recorded by OASA\")."
	case archive.TagsID3:
		return "Embedded tags: ID3v2.4 (station, date, location, source address, \"Recorded by OASA\")."
	case archive.TagsNone:
		return "Embedded tags: none; this file format holds no tags OASA can write without re-encoding."
	}
	return ""
}

// dayMetaFile is a written per-day metadata file.
type dayMetaFile struct {
	name, path, sum string
	size            int64
}

// dayMetaFiles builds the metadata files of a day, writes them into dir
// and returns them; nil when archive indexes are off. info is nil for a
// titles-only day (no CUE sheet, no positions).
func (s *Server) dayMetaFiles(ctx context.Context, station int64, day, dir, base string, info *dayInfo) ([]dayMetaFile, error) {
	if !s.ArchiveIndexes {
		return nil, nil
	}
	bodies, err := s.dayMetaBodies(ctx, station, day, base, info)
	if err != nil {
		return nil, err
	}
	var files []dayMetaFile
	for _, b := range bodies {
		path := filepath.Join(dir, b.name)
		_ = os.Remove(path)
		if err := writeSynced(path, b.body); err != nil {
			return nil, err
		}
		sum, size, err := fileDigest(path)
		if err != nil {
			return nil, err
		}
		files = append(files, dayMetaFile{name: b.name, path: path, sum: sum, size: size})
	}
	return files, nil
}

// insertDayMetaFiles adds the rows of freshly written metadata files
// inside the render transaction. Without upload_indexes they stay local.
func (s *Server) insertDayMetaFiles(ctx context.Context, tx *sql.Tx, files []dayMetaFile, station int64, day, slug string, rule dailyRule,
	itemID, fileStatus, title string) error {
	if !rule.UploadIndexes {
		itemID, fileStatus, rule.Destinations = "", "local", nil
	}
	for _, f := range files {
		random, err := randomID(18)
		if err != nil {
			return err
		}
		if err := insertDailyFile(ctx, tx, dailyFileRow{ID: "day-" + random, StationID: station, Slug: slug, Day: day, Kind: metaKind,
			ItemID: itemID, Filename: f.name, Path: f.path, SHA256: f.sum, Size: f.size, Title: title, Status: fileStatus, Part: "day",
			NoDerive: true}, rule, s.clock()); err != nil {
			return err
		}
	}
	return nil
}

// writeDayMetaRevisions stores the metadata files of a day as new
// revisions where their content changed.
func (s *Server) writeDayMetaRevisions(ctx context.Context, station int64, day, base string, info *dayInfo) error {
	if !s.ArchiveIndexes {
		return nil
	}
	var publish bool
	if err := s.DB.QueryRowContext(ctx, `SELECT upload_indexes FROM go_daily_archive_rules WHERE station_id=?`, station).Scan(&publish); err != nil {
		return err
	}
	bodies, err := s.dayMetaBodies(ctx, station, day, base, info)
	if err != nil {
		return err
	}
	for _, b := range bodies {
		if _, err := s.writeDayFileRevision(ctx, station, day, metaKind, "day", b.name, b.body, publish); err != nil {
			return err
		}
	}
	return nil
}

// reviseDayMetaFiles rebuilds the metadata files of an archived day (new
// titles, programmes) and adds changed ones as revisions. Days archived
// before the files existed are left alone, so an upgrade does not add
// files to every recent item at once.
func (s *Server) reviseDayMetaFiles(ctx context.Context, rule dailyRule, day string) error {
	if !s.ArchiveIndexes {
		return nil
	}
	if taken, err := s.takenDown(ctx, rule.StationID, day); err != nil || taken {
		return err
	}
	var slug, item string
	var audio, meta int
	if err := s.DB.QueryRowContext(ctx, `SELECT s.slug,d.item_id,(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id
		AND f.day=d.day AND f.kind='audio'),(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id
		AND f.day=d.day AND f.kind='meta') FROM stations s JOIN go_daily_archive_days d ON d.station_id=s.id WHERE s.id=? AND d.day=?`,
		rule.StationID, day).Scan(&slug, &item, &audio, &meta); err != nil {
		return err
	}
	if meta == 0 {
		return nil
	}
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return err
	}
	if item == "" {
		item = slug + "-" + start.Format("20060102")
	}
	if audio == 0 {
		return s.writeDayMetaRevisions(ctx, rule.StationID, day, item, nil)
	}
	info, err := s.dayInfoFor(ctx, rule.StationID, day, false)
	if errors.Is(err, errLegacyHeld) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.writeDayMetaRevisions(ctx, rule.StationID, day, item, &info)
}

type metaBody struct {
	name string
	body []byte
}

// dayMetaBodies renders the metadata files of a day.
func (s *Server) dayMetaBodies(ctx context.Context, station int64, day, base string, info *dayInfo) ([]metaBody, error) {
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return nil, err
	}
	end := start.AddDate(0, 0, 1)
	var name, slug string
	if err := s.DB.QueryRowContext(ctx, `SELECT name,slug FROM stations WHERE id=?`, station).Scan(&name, &slug); err != nil {
		return nil, err
	}
	rows, _, err := loadTracks(ctx, s.DB, station, start, end, maxMetaTracks)
	if err != nil {
		return nil, err
	}
	if err := fillTrackEnds(ctx, s.DB, station, rows, s.clock()); err != nil {
		return nil, err
	}
	programmes, err := s.dayProgrammes(ctx, station, start, end)
	if err != nil {
		return nil, err
	}
	tracks, err := tracksJSON(name, day, rows, info)
	if err != nil {
		return nil, err
	}
	out := []metaBody{{base + "-tracks.json", tracks}}
	if len(programmes) > 0 {
		list, err := programmesJSON(name, day, programmes, info)
		if err != nil {
			return nil, err
		}
		out = append(out, metaBody{base + "-programmes.json", list}, metaBody{base + "-guide.xmltv", programmesXMLTV(name, slug, programmes)})
	}
	if info != nil {
		var before *trackRow
		if entry, err := titleLogStart(ctx, s.DB, station, start); err == nil && entry != nil {
			before = &trackRow{Epoch: epochSeconds(start), Raw: entry.Raw}
		}
		if cue := info.cueSheet(rows, before); cue != "" {
			out = append(out, metaBody{base + ".cue", []byte(cue)})
		}
	}
	return out, nil
}

func indentedJSON(value any) ([]byte, error) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// locate is where a moment is in the archived audio: the file and the
// offset in it.
func (d dayInfo) locate(at time.Time) (string, time.Duration, bool) {
	if len(d.hours) == 0 && d.dayFile != "" {
		if offset := d.offset(at); offset >= 0 {
			return d.dayFile, offset, true
		}
	}
	for _, list := range [][]partLayout{d.hours, d.late} {
		for _, l := range list {
			if offset := l.offset(at); offset >= 0 {
				return l.File, offset, true
			}
		}
	}
	return "", 0, false
}

type metaTrack struct {
	Start         string   `json:"start"`
	End           *string  `json:"end"`
	File          *string  `json:"file"`
	OffsetSeconds *float64 `json:"offset_seconds"`
	Position      *string  `json:"position"`
	Raw           string   `json:"raw"`
	Artist        string   `json:"artist"`
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	Source        string   `json:"source"`
	Flapping      bool     `json:"flapping"`
	NoTitle       bool     `json:"no_title"`
	Ignored       bool     `json:"ignored"`
	Late          bool     `json:"late"`
}

// tracksJSON lists every stored title change of the day.
func tracksJSON(station, day string, rows []trackRow, info *dayInfo) ([]byte, error) {
	tracks := make([]metaTrack, 0, len(rows))
	for _, r := range rows {
		at := epochTime(r.Epoch)
		t := metaTrack{Start: at.Format(time.RFC3339Nano), Raw: r.Raw, Artist: r.Artist, Title: r.Title, URL: r.StreamURL,
			Source: r.Source, Flapping: r.Flap, NoTitle: r.NoTitle || r.Raw == "", Ignored: r.Ignored, Late: r.Late}
		if r.End > r.Epoch {
			end := epochTime(r.End).Format(time.RFC3339Nano)
			t.End = &end
		}
		if info != nil {
			if file, offset, ok := info.locate(at); ok {
				seconds := math.Round(offset.Seconds()*1000) / 1000
				position := clock(offset)
				t.File, t.OffsetSeconds, t.Position = &file, &seconds, &position
			}
		}
		tracks = append(tracks, t)
	}
	return indentedJSON(struct {
		Station     string      `json:"station"`
		Day         string      `json:"day"`
		GeneratedBy string      `json:"generated_by"`
		Note        string      `json:"note"`
		Tracks      []metaTrack `json:"tracks"`
	}{station, day, "OASA", "Times are UTC observation times; offsets are positions in the archived file (null: not recorded).", tracks})
}

type metaProgramme struct {
	Start        string `json:"start"`
	End          string `json:"end"`
	EndEstimated bool   `json:"end_estimated"`
	Title        string `json:"title"`
	Source       string `json:"source"`
	Observed     bool   `json:"observed"`
	Position     string `json:"position,omitempty"`
}

func programmesJSON(station, day string, programmes []dayProgramme, info *dayInfo) ([]byte, error) {
	list := make([]metaProgramme, 0, len(programmes))
	for _, p := range programmes {
		m := metaProgramme{Start: p.start.UTC().Format(time.RFC3339), End: p.end.UTC().Format(time.RFC3339), EndEstimated: p.estimated,
			Title: p.title, Source: p.source, Observed: p.observed}
		if info != nil {
			m.Position = info.programmePosition(p)
		}
		list = append(list, m)
	}
	return indentedJSON(struct {
		Station     string          `json:"station"`
		Day         string          `json:"day"`
		GeneratedBy string          `json:"generated_by"`
		Programmes  []metaProgramme `json:"programmes"`
	}{station, day, "OASA", list})
}

func xmlText(value string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}

// programmesXMLTV is the day's programme guide as XMLTV.
func programmesXMLTV(station, slug string, programmes []dayProgramme) []byte {
	channel := slug + ".oasa"
	stamp := func(t time.Time) string { return t.UTC().Format("20060102150405") + " +0000" }
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE tv SYSTEM \"xmltv.dtd\">\n<tv generator-info-name=\"OASA\">\n")
	fmt.Fprintf(&b, "  <channel id=\"%s\">\n    <display-name>%s</display-name>\n  </channel>\n", xmlText(channel), xmlText(station))
	for _, p := range programmes {
		fmt.Fprintf(&b, "  <programme start=\"%s\" stop=\"%s\" channel=\"%s\">\n    <title>%s</title>\n    <desc>%s</desc>\n  </programme>\n",
			stamp(p.start), stamp(p.end), xmlText(channel), xmlText(p.title), xmlText(p.source))
	}
	b.WriteString("</tv>\n")
	return []byte(b.String())
}

// cueText makes a value safe inside a quoted CUE field.
func cueText(value string) string {
	value = strings.Map(func(r rune) rune {
		if r == '"' {
			return '\''
		}
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, value)
	return strings.Join(strings.Fields(value), " ")
}

// cueTime is mm:ss:ff with 75 frames per second; minutes may exceed 99.
func cueTime(d time.Duration) string {
	frames := int64(math.Round(d.Seconds() * 75))
	return fmt.Sprintf("%02d:%02d:%02d", frames/(75*60), frames/75%60, frames%75)
}

// cueSheet is the CUE sheet of the day's audio files (the day file or the
// hour files): a TRACK with TITLE and PERFORMER per observed title, at the
// first recorded moment it played, and gaps as REM comments. before is the
// title still playing when the day began, if known. It returns "" when
// there is no audio file.
func (d dayInfo) cueSheet(rows []trackRow, before *trackRow) string {
	var files []partLayout
	if len(d.hours) == 0 && d.dayFile != "" {
		l := partLayout{File: d.dayFile, Ext: d.ext, Window: [2]time.Time{d.start, d.start.AddDate(0, 0, 1)}}
		for _, span := range d.spans {
			from := span.Segment.Start.Add(span.Offset)
			l.Spans = append(l.Spans, layoutSpan{Start: from, End: from.Add(span.Length)})
		}
		files = append(files, l)
	}
	files = append(files, d.hours...)
	if len(files) == 0 {
		return ""
	}
	var tracks []trackRow
	if before != nil {
		tracks = append(tracks, *before)
	}
	for _, r := range rows {
		if r.NoTitle || r.Raw == "" || r.Ignored || r.Flap {
			continue
		}
		tracks = append(tracks, r)
	}
	var b strings.Builder
	b.WriteString("REM COMMENT \"Made by OASA (online audio stream archiver). Times are estimated recording times; gaps are not filled.\"\n")
	fmt.Fprintf(&b, "REM DATE \"%s\"\n", d.day)
	fmt.Fprintf(&b, "PERFORMER \"%s\"\n", cueText(d.station))
	fmt.Fprintf(&b, "TITLE \"%s\"\n", cueText(d.station+" – "+d.day+" (UTC)"))
	number := 0
	for _, l := range files {
		kind := "WAVE"
		if strings.EqualFold(filepath.Ext(l.File), ".mp3") {
			kind = "MP3"
		}
		fmt.Fprintf(&b, "FILE \"%s\" %s\n", cueText(l.File), kind)
		type event struct {
			at   time.Time
			line string
		}
		var events []event
		for i, t := range tracks {
			next := d.start.AddDate(0, 0, 1)
			if i+1 < len(tracks) {
				next = epochTime(tracks[i+1].Epoch)
			}
			lo, hi := maxTime(epochTime(t.Epoch), l.Window[0]), minTime(next, l.Window[1])
			var at time.Time
			for _, span := range l.Spans {
				from := maxTime(span.Start, lo)
				if from.Before(minTime(span.End, hi)) {
					at = from
					break
				}
			}
			if at.IsZero() {
				continue
			}
			number++
			title, performer := t.Title, t.Artist
			if title == "" {
				title, performer = t.Raw, ""
			}
			line := fmt.Sprintf("  TRACK %02d AUDIO\n    TITLE \"%s\"\n", number, cueText(title))
			if performer != "" {
				line += fmt.Sprintf("    PERFORMER \"%s\"\n", cueText(performer))
			}
			line += fmt.Sprintf("    REM UTC \"%s\"\n    INDEX 01 %s\n", at.UTC().Format(time.RFC3339), cueTime(l.offset(at)))
			events = append(events, event{at, line})
		}
		for _, gap := range d.gaps {
			if gap.Start.Before(l.Window[0]) || !gap.Start.Before(l.Window[1]) {
				continue
			}
			events = append(events, event{gap.Start, fmt.Sprintf("REM GAP \"%s – %s UTC, %s, at %s\"\n", gap.Start.UTC().Format("15:04:05"),
				clockOrEnd(gap.End, d.start), clock(gap.End.Sub(gap.Start)), cueTime(l.positionBefore(gap.Start)))})
		}
		sort.SliceStable(events, func(i, j int) bool { return events[i].at.Before(events[j].at) })
		for _, e := range events {
			b.WriteString(e.line)
		}
	}
	return b.String()
}
