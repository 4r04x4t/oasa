// The recorder remains experimental pending sustained operational validation.
package recorder

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var safeSlug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,100}$`)

type Station struct {
	ID             int64
	Slug           string
	URL            string
	Profile        Profile
	Mode           string
	Codec          string
	Bitrate        string
	SourceCodec    string
	SegmentSeconds int
}

// Worker supervises a single explicitly started station. It does not own db
// or delete archived files. Run returns only on cancellation or invalid setup.
type Worker struct {
	DB         *sql.DB
	Root       string
	FFmpeg     string
	FFprobe    string
	StallAfter time.Duration
	Logger     *log.Logger
	OnEvent    func(state string, err error)
}

func (w *Worker) ffprobe() string {
	if w.FFprobe == "" {
		return "ffprobe"
	}
	return w.FFprobe
}

func (station Station) encoding(source string) ([]string, string, error) {
	if station.Profile != "" {
		return station.Profile.Encoding(source)
	}
	return LegacyEncoding(station.Mode, station.Codec, station.Bitrate, source)
}

func (station Station) copiesSource() bool {
	return station.Profile == Copy || station.Profile == "" && station.Mode == "bypass"
}

func (w *Worker) logf(format string, args ...any) {
	if w.Logger != nil {
		w.Logger.Printf(format, args...)
	} else {
		log.Printf(format, args...)
	}
}

func (w *Worker) Run(ctx context.Context, station Station) error {
	if w.DB == nil || !safeSlug.MatchString(station.Slug) || station.ID <= 0 {
		return errors.New("invalid worker or station")
	}
	u, err := url.Parse(station.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("station URL must be HTTP or HTTPS")
	}
	codec := station.SourceCodec
	if codec == "" && station.copiesSource() {
		codec = "mp3"
	}
	_, _, err = station.encoding(codec)
	if err != nil {
		return err
	}
	if station.SegmentSeconds < 1 || station.SegmentSeconds > 3600 {
		return errors.New("segment duration must be between 1 and 3600 seconds")
	}
	root, err := filepath.Abs(w.Root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, station.Slug), 0700); err != nil {
		return err
	}
	if _, err := archiveRoot(root, station.Slug); err != nil {
		return err
	}
	binary := w.FFmpeg
	if binary == "" {
		binary = "ffmpeg"
	}
	if _, err := exec.LookPath(binary); err != nil {
		return fmt.Errorf("ffmpeg: %w", err)
	}
	if _, err := exec.LookPath(w.ffprobe()); err != nil {
		return fmt.Errorf("ffprobe: %w", err)
	}
	backoff := time.Second
	for ctx.Err() == nil {
		if w.OnEvent != nil {
			w.OnEvent("connecting", nil)
		}
		started := time.Now()
		source := station.SourceCodec
		var runErr error
		if source == "" && station.copiesSource() {
			source, runErr = w.probeSource(ctx, station.URL)
		}
		if runErr == nil {
			var encoding []string
			var ext string
			encoding, ext, runErr = station.encoding(source)
			if runErr == nil {
				runErr = w.capture(ctx, root, station, binary, encoding, ext)
			}
		}
		if err := runErr; err != nil {
			if ctx.Err() == nil {
				w.logf("station %d capture failed: %v", station.ID, err)
				if w.OnEvent != nil {
					w.OnEvent("backoff", err)
				}
			} else if !errors.Is(err, ctx.Err()) {
				w.logf("station %d finalization failed: %v", station.ID, err)
			}
		}
		if ctx.Err() != nil {
			break
		}
		if time.Since(started) >= time.Minute {
			backoff = time.Second
		}
		w.logf("station %d reconnecting in %s", station.ID, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
	return nil
}

func (w *Worker) probeSource(ctx context.Context, source string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, w.ffprobe(), "-v", "error", "-rw_timeout", "8000000",
		"-protocol_whitelist", "http,https,tcp,tls,crypto", "-select_streams", "a:0", "-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1", source)
	output, err := cmd.Output()
	if err != nil {
		return "", errors.New("source audio codec probe failed")
	}
	codec := strings.TrimSpace(string(output))
	if _, _, err := Copy.Encoding(codec); err != nil {
		return "", err
	}
	return codec, nil
}

// archiveRoot ensures a pre-existing station directory isn't a symlink escape.
func archiveRoot(root, slug string) (string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	station, err := filepath.EvalSymlinks(filepath.Join(root, slug))
	if err != nil {
		return "", err
	}
	if station != filepath.Join(root, slug) {
		return "", errors.New("station directory must not be a symlink")
	}
	return station, nil
}

func (w *Worker) capture(ctx context.Context, root string, station Station, binary string, encoding []string, ext string) error {
	stationDir, err := archiveRoot(root, station.Slug)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(stationDir, "run-")
	if err != nil {
		return err
	}
	list := filepath.Join(dir, "segments.csv")
	pattern := filepath.Join(dir, "segment-%09d"+ext)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-stats_period", "0.5", "-progress", "pipe:1", "-rw_timeout", "15000000", "-protocol_whitelist", "http,https,tcp,tls,crypto", "-i", station.URL, "-map", "0:a:0", "-vn"}
	args = append(args, encoding...)
	args = append(args, "-f", "segment", "-segment_time", strconv.Itoa(station.SegmentSeconds), "-reset_timestamps", "1",
		"-segment_list", list, "-segment_list_type", "csv", pattern)
	cmd := exec.Command(binary, args...)
	// FFmpeg diagnostics can contain stream URLs or credentials; do not log them.
	progress, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if w.OnEvent != nil {
		w.OnEvent("starting", nil)
	}
	type anchorResult struct {
		at     time.Time
		micros int64
		err    error
	}
	anchors := make(chan anchorResult, 32)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		defer close(anchors)
		scanner := bufio.NewScanner(progress)
		var micros int64
		haveTime, sent := false, false
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "out_time_us=") {
				var parseErr error
				micros, parseErr = strconv.ParseInt(strings.TrimPrefix(line, "out_time_us="), 10, 64)
				haveTime = parseErr == nil && micros >= 0 && micros <= (30*24*time.Hour).Microseconds()
			}
			if haveTime && strings.HasPrefix(line, "progress=") {
				result := anchorResult{at: time.Now().UTC(), micros: micros}
				if !sent {
					anchors <- result
				} else {
					select {
					case anchors <- result:
					default:
					}
				}
				sent = true
			}
		}
		if !sent {
			anchors <- anchorResult{err: errors.New("FFmpeg supplied no usable progress timestamp")}
		}
	}()
	done := make(chan error, 1)
	go func() {
		<-progressDone
		done <- cmd.Wait()
	}()
	stall := w.StallAfter
	if stall <= 0 {
		stall = 45 * time.Second
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastChange := time.Now()
	var lastSize int64 = -1
	indexed := make(map[string]bool)
	anchorReady := false
	var checkpoint runAnchor
	saveResult := func(result anchorResult) error {
		if result.err != nil {
			return result.err
		}
		first := !anchorReady
		next, err := advanceCheckpoint(checkpoint, result.at, result.micros)
		if err != nil {
			return err
		}
		if err := saveCheckpoint(dir, next, first); err != nil {
			return fmt.Errorf("save run anchor: %w", err)
		}
		checkpoint = next
		anchorReady = true
		if first && w.OnEvent != nil {
			w.OnEvent("recording", nil)
		}
		return nil
	}
	index := func() {
		if !anchorReady {
			return
		}
		indexCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := indexManifest(indexCtx, w.DB, root, station.ID, dir, w.ffprobe(), indexed); err != nil {
			w.logf("station %d indexing finalized segments: %v", station.ID, err)
		}
	}
	drain := func() error {
		if anchors == nil {
			return nil
		}
		for result := range anchors {
			if err := saveResult(result); err != nil {
				anchors = nil
				return err
			}
		}
		anchors = nil
		return nil
	}
	var cause error
	for cause == nil {
		select {
		case <-ctx.Done():
			cause = ctx.Err()
		case result, ok := <-anchors:
			if !ok {
				anchors = nil
			} else {
				cause = saveResult(result)
			}
		case err := <-done:
			if anchorErr := drain(); anchorErr != nil {
				return anchorErr
			}
			index()
			if err == nil {
				return errors.New("stream ended")
			}
			return fmt.Errorf("ffmpeg exited: %w", err)
		case <-ticker.C:
			index()
			size, err := totalAudioBytes(dir, ext)
			if err != nil {
				cause = err
			} else if size != lastSize {
				lastSize, lastChange = size, time.Now()
			} else if time.Since(lastChange) >= stall {
				cause = errors.New("recording stalled")
			}
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		w.logf("station %d signal failed: %v", station.ID, err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		if err := cmd.Process.Kill(); err != nil {
			w.logf("station %d kill failed: %v", station.ID, err)
		}
		<-done
	}
	if errors.Is(cause, ctx.Err()) {
		if err := drain(); err != nil {
			return err
		}
	}
	index()
	return cause
}

func totalAudioBytes(dir, ext string) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var size int64
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ext {
			info, err := entry.Info()
			if err != nil {
				return 0, err
			}
			size += info.Size()
		}
	}
	return size, nil
}
