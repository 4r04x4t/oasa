package metadata

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Formats of the plain-text title log.
const (
	FormatTimestamps = "timestamps"
	FormatTracklist  = "tracklist"
)

// ValidLogFormat reports whether format is a title log format ("" is the
// default, timestamps).
func ValidLogFormat(format string) bool {
	return format == "" || format == FormatTimestamps || format == FormatTracklist
}

// flapWindow is how short an interruption (a different title or a blank)
// may be for A→B→A to count as flapping, and for a track list to write A
// only once.
const flapWindow = 3 * time.Second

// syncInterval is the longest time a written line waits for fsync.
const syncInterval = 10 * time.Second

// LogEntry is one stored change as the text log sees it.
type LogEntry struct {
	At      time.Time
	Raw     string
	NoTitle bool
	Flap    bool
	Ignored bool
}

// LogFilter applies a format's rules to entries in time order. The same
// rules write the file as titles arrive and render downloads from the
// database.
type LogFilter struct {
	Format  string
	last    string
	blank   bool
	blankAt time.Time
}

// Line returns the text line of e without the line break, or false when
// the format leaves e out. Ignored titles are never written. Timestamps
// format writes every other change, a "no title" entry as "-". Track list
// format writes only titles: no blanks, no flapping and no identical
// consecutive repeats; a title that comes back after a blank of less than
// 3 seconds is the same play.
func (f *LogFilter) Line(e LogEntry) (string, bool) {
	if e.Ignored {
		return "", false
	}
	text := CleanText(e.Raw)
	if f.Format == FormatTracklist {
		if e.NoTitle || text == "" {
			if !f.blank {
				f.blank, f.blankAt = true, e.At
			}
			return "", false
		}
		if e.Flap {
			return "", false
		}
		if text == f.last && (!f.blank || e.At.Sub(f.blankAt) < flapWindow) {
			f.blank = false
			return "", false
		}
		f.last, f.blank = text, false
		return text, true
	}
	if e.NoTitle || text == "" {
		text = "-"
	}
	return e.At.UTC().Format(time.RFC3339) + "\t" + text, true
}

// SafeStreamURL removes credentials from a stream address for display:
// the user information and the query (which often carries tokens).
func SafeStreamURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(invalid address)"
	}
	u.User = nil
	if u.RawQuery != "" {
		u.RawQuery = ""
		u.ForceQuery = false
		return CleanText(u.String() + "?…")
	}
	u.Fragment = ""
	return CleanText(u.String())
}

// LogHeader is the comment block at the top of a title log file.
func LogHeader(station, stream, format string) string {
	name := "with timestamps"
	if format == FormatTracklist {
		name = "track list"
	}
	return "# OASA title log: " + CleanText(station) + "\n" +
		"# Stream: " + SafeStreamURL(stream) + "\n" +
		"# Times are UTC (RFC 3339). Format: " + name + "\n"
}

// ContinuedLine is the comment naming the title still playing when a day
// starts; it continues the title, it is not a new entry.
func ContinuedLine(day time.Time, e LogEntry) string {
	return "# Playing at " + day.UTC().Format(time.RFC3339) + ": " + CleanText(e.Raw) +
		" (since " + e.At.UTC().Format(time.RFC3339) + ")\n"
}

// TextLog appends a station's titles to one plain-text file per UTC day,
// <dir>/YYYY-MM-DD.txt. There is one TextLog per directory in the process,
// so two trackers of one station never interleave lines: every line is a
// single write to an O_APPEND handle under a mutex. Files are never
// truncated; a torn last line from a crash is closed with a line break
// before appending. Lines are fsynced at most 10 seconds after they are
// written and on Close.
type TextLog struct {
	dir     string
	mu      sync.Mutex
	station string
	stream  string
	format  string
	refs    int
	file    *os.File
	day     string
	filter  LogFilter
	open    *LogEntry
	dirty   bool
	// dirs are directories whose new entries (a new day file, a new
	// metadata directory) are fsynced with the next sync.
	dirs   []string
	synced time.Time
	timer  *time.Timer
}

var textLogs = struct {
	sync.Mutex
	m map[string]*TextLog
}{m: map[string]*TextLog{}}

// OpenTextLog returns the shared log of dir, creating it on first use; the
// station name, stream address and format of the latest caller apply to
// files created from then on. Every OpenTextLog needs a Close.
func OpenTextLog(dir, station, stream, format string) (*TextLog, error) {
	if !ValidLogFormat(format) {
		return nil, errors.New("invalid title log format")
	}
	if format == "" {
		format = FormatTimestamps
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	textLogs.Lock()
	defer textLogs.Unlock()
	l := textLogs.m[abs]
	if l == nil {
		l = &TextLog{dir: abs}
		textLogs.m[abs] = l
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.format != format && l.file != nil {
		// A changed format starts with the next file; the filter of the
		// current file stays as it is.
		_ = l.closeFile()
	}
	l.station, l.stream, l.format = station, stream, format
	l.refs++
	return l, nil
}

// Dir is the directory of the log files.
func (l *TextLog) Dir() string { return l.dir }

// tracklist reports whether the log is written in the track list format.
func (l *TextLog) tracklist() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.format == FormatTracklist
}

// Append writes e to the file of its UTC day when the format includes it.
func (l *TextLog) Append(e LogEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	day := e.At.UTC().Format("2006-01-02")
	if l.file == nil || l.day != day {
		if err := l.openDay(day); err != nil {
			return err
		}
	}
	line, ok := l.filter.Line(e)
	if !e.Ignored {
		if e.NoTitle {
			l.open = nil
		} else {
			// Flapping titles count too: the title that comes back after a
			// short interruption is the one playing.
			entry := e
			l.open = &entry
		}
	}
	if !ok {
		return nil
	}
	if _, err := l.file.Write([]byte(line + "\n")); err != nil {
		// A failed write may have left part of the line (a full disk): the
		// file is closed, and the next line reopens it and ends the torn
		// line first.
		l.stopTimerLocked()
		_ = l.file.Close()
		l.file, l.day = nil, ""
		return err
	}
	l.dirty = true
	if time.Since(l.synced) >= syncInterval {
		return l.syncLocked()
	}
	// No line waits longer than 10 seconds for its fsync, even when no
	// other line or checkpoint follows.
	if l.timer == nil {
		l.timer = time.AfterFunc(syncInterval-time.Since(l.synced), func() {
			l.mu.Lock()
			l.timer = nil
			err := l.syncLocked()
			l.mu.Unlock()
			if err != nil {
				logLimited("title log "+l.dir, "title log: "+err.Error())
			}
		})
	}
	return nil
}

func (l *TextLog) stopTimerLocked() {
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
}

// Sync fsyncs written lines when force is set or 10 seconds have passed
// since the last fsync.
func (l *TextLog) Sync(force bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !force && time.Since(l.synced) < syncInterval {
		return nil
	}
	return l.syncLocked()
}

func (l *TextLog) syncLocked() error {
	if l.file == nil || !l.dirty {
		return nil
	}
	l.synced = time.Now()
	l.dirty = false
	if err := l.file.Sync(); err != nil {
		return err
	}
	// A synced line of a new file is only durable once its directory
	// entry is.
	for len(l.dirs) > 0 {
		if err := syncDir(l.dirs[0]); err != nil {
			return err
		}
		l.dirs = l.dirs[1:]
	}
	return nil
}

// Close fsyncs, and closes the file when the last user closes the log.
func (l *TextLog) Close() error {
	textLogs.Lock()
	defer textLogs.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refs--
	if l.refs > 0 {
		return l.syncLocked()
	}
	delete(textLogs.m, l.dir)
	return l.closeFile()
}

func (l *TextLog) closeFile() error {
	if l.file == nil {
		return nil
	}
	l.stopTimerLocked()
	err := errors.Join(l.syncLocked(), l.file.Close())
	l.file, l.day = nil, ""
	return err
}

// openDay closes the current file and opens (or creates) the one of day.
func (l *TextLog) openDay(day string) error {
	if err := l.closeFile(); err != nil {
		return err
	}
	if _, err := os.Stat(l.dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(l.dir, 0700); err != nil {
			return err
		}
		l.dirs = append(l.dirs, filepath.Dir(l.dir))
	}
	path := filepath.Join(l.dir, day+".txt")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	filter := LogFilter{Format: l.format}
	if info.Size() == 0 {
		l.dirs = append(l.dirs, l.dir)
		head := LogHeader(l.station, l.stream, l.format)
		if l.open != nil {
			start, _ := time.Parse("2006-01-02", day)
			if l.open.At.Before(start) {
				head += ContinuedLine(start, *l.open)
			}
		}
		if _, err := file.Write([]byte(head)); err != nil {
			file.Close()
			return err
		}
	} else {
		last, torn, err := lastLine(path, info.Size())
		if err != nil {
			file.Close()
			return err
		}
		if torn {
			if _, err := file.Write([]byte("\n")); err != nil {
				file.Close()
				return err
			}
			last = ""
		}
		if l.format == FormatTracklist && !strings.HasPrefix(last, "#") {
			filter.last = last
		}
	}
	l.file, l.day, l.filter, l.dirty = file, day, filter, true
	return nil
}

// lastLine returns the last complete line of a file (from its last 4 KiB)
// and whether the file ends without a line break (a torn write).
func lastLine(path string, size int64) (string, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	from := max(size-4096, 0)
	tail := make([]byte, size-from)
	if _, err := file.ReadAt(tail, from); err != nil && !errors.Is(err, io.EOF) {
		return "", false, err
	}
	if len(tail) > 0 && tail[len(tail)-1] != '\n' {
		return "", true, nil
	}
	tail = bytes.TrimRight(tail, "\n")
	if i := bytes.LastIndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:]
	}
	return string(tail), false, nil
}

// syncDir fsyncs a directory. Systems that cannot fsync a directory
// (Windows) are not an error.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && runtime.GOOS != "windows" {
		return err
	}
	return nil
}
