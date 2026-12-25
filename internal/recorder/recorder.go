// The recorder remains experimental pending sustained operational validation.
package recorder

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/useragent"
)

var safeSlug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,100}$`)

type Station struct {
	ID      int64
	Slug    string
	URL     string
	Profile Profile
	Mode    string
	Codec   string
	Bitrate string
	// Sound are the encoder choices of the station form's formats.
	Sound          Sound
	SourceCodec    string
	SegmentSeconds int
	// UserAgent is sent to the stream server by FFmpeg and ffprobe; ""
	// keeps FFmpeg's own Lavf/<version>.
	UserAgent string
}

// userAgentArgs returns the FFmpeg input option for a custom User-Agent. The
// value is a separate argv element, so a leading "-" is still a value.
func userAgentArgs(ua string) []string {
	if ua == "" {
		return nil
	}
	return []string{"-user_agent", ua}
}

// Worker supervises a single explicitly started station. It does not own db
// or delete archived files. Run returns only on cancellation or invalid setup.
type Worker struct {
	DB      *sql.DB
	Root    string
	FFmpeg  string
	FFprobe string
	// StallAfter ends a capture whose files have not grown for this long; 0
	// means 45 seconds. A source that sends nothing at all is ended earlier,
	// by FFmpeg's own network timeout.
	StallAfter time.Duration
	Logger     *log.Logger
	OnEvent    func(state string, err error)
	// OnSource reports the probed source and the chosen encoding before each
	// capture attempt.
	OnSource func(info SourceInfo, decision string)
	// Effort returns the encoder effort for the next capture attempt; nil
	// means DefaultEffort.
	Effort func() Effort
	// OnProcess reports the FFmpeg process ID when a capture starts, and 0
	// when it has exited.
	OnProcess func(pid int)
	// OnProgress reports, about once a second, the audio bytes written so
	// far in this capture (FFmpeg's own size report is N/A for segments).
	OnProgress func(outputBytes int64)
	// OnIndexed is called after new segments were indexed (finalized or
	// salvaged), so the offload worker can copy them right away.
	OnIndexed func(stationID int64)
	// unfinished takes the directory of an ended run whose final indexing or
	// salvage failed; Run retries it.
	unfinished func(dir string)
}

func (w *Worker) stallAfter() time.Duration {
	if w.StallAfter <= 0 {
		return 45 * time.Second
	}
	return w.StallAfter
}

func (w *Worker) ffmpeg() string {
	if w.FFmpeg == "" {
		return "ffmpeg"
	}
	return w.FFmpeg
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

// probeRequired reports whether the encoding cannot be chosen without the
// source codec. Fixed Opus profiles probe opportunistically to avoid exceeding
// the source bit rate; legacy transcoding keeps its explicit settings.
func (station Station) probeRequired() bool {
	return station.copiesSource() || station.Profile == Auto || station.Profile == AutoCompact ||
		station.Profile == Efficient || station.Profile == Lossless
}

func (station Station) probeUseful() bool {
	return station.probeRequired() || station.Profile != "" || station.formFLAC()
}

// formFLAC reports whether the station form asks for FLAC. Which FLAC settings
// fit depends on the source, so it is probed when possible.
func (station Station) formFLAC() bool {
	return station.Profile == "" && station.Mode == "transcode" && station.Codec == "flac"
}

func (station Station) plan(info SourceInfo, effort Effort) (Plan, error) {
	if station.Profile != "" {
		plan, err := station.Profile.PlanWith(info, effort)
		if err == nil && plan.Decision != "copy" {
			level := effort.opus()
			if plan.Ext == ".flac" {
				level = effort.flac()
			}
			plan.Decision += fmt.Sprintf(", level %d", level)
		}
		return plan, err
	}
	args, ext, err := LegacyEncoding(station.Mode, station.Codec, station.Bitrate, info.Codec)
	if err != nil {
		return Plan{}, err
	}
	if station.formFLAC() {
		args = flacArgs(effort)
		switch info.Codec {
		case "flac":
			args = append([]string{"-af", sampleClock}, args...)
		case "mp3", "aac", "opus", "vorbis":
			// FFmpeg decodes these to more than 16 bits and would store 24,
			// which makes the files half as large again for nothing.
			args = append(args, "-sample_fmt", "s16")
		}
		args = append(args, station.Sound.args("flac")...)
		return Plan{Args: args, Ext: ext, Decision: "legacy flac"}, nil
	}
	decision := "copy"
	if station.Mode != "bypass" {
		args = append(args, station.Sound.args(station.Codec)...)
		decision = "legacy " + station.Codec + " " + station.Bitrate
	}
	return Plan{Args: args, Ext: ext, Decision: decision}, nil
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
	if !useragent.Valid(station.UserAgent) {
		return errors.New("station User-Agent is invalid")
	}
	codec := station.SourceCodec
	if codec == "" {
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
	// Runs that ended while they could not be indexed are retried beside the
	// recording, one at a time. Run waits for the retries, so Recover never
	// works on the same directories.
	var retries sync.WaitGroup
	defer retries.Wait()
	slot := make(chan struct{}, 1)
	w.unfinished = func(dir string) {
		retries.Add(1)
		go func() {
			defer retries.Done()
			w.retryEndedRun(ctx, slot, root, station.ID, dir)
		}()
	}
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		if err := w.attempt(ctx, root, station, binary); err != nil {
			if ctx.Err() == nil {
				w.logf("station %d capture failed: %v", station.ID, err)
				if w.OnEvent != nil {
					cause := err
					if errors.Is(err, errPanicked) {
						cause = nil // no new text for the interface; the log has it
					}
					w.OnEvent("backoff", cause)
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

// errPanicked is work that ended in a panic.
var errPanicked = errors.New("recovered from a panic")

// panicked logs a recovered panic with its stack.
func (w *Worker) panicked(stationID int64, what string, value any) error {
	w.logf("station %d %s: panic: %v\n%s", stationID, what, value, debug.Stack())
	return errPanicked
}

// attempt probes the source and records it until the capture ends. A panic
// fails only this attempt: the station connects again and the process, with
// the other stations' recordings, goes on.
func (w *Worker) attempt(ctx context.Context, root string, station Station, binary string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = w.panicked(station.ID, "recorder", p)
		}
	}()
	if w.OnEvent != nil {
		w.OnEvent("connecting", nil)
	}
	info := SourceInfo{Codec: station.SourceCodec}
	if info.Codec == "" && station.probeUseful() {
		info, err = w.probeSource(ctx, station.URL, station.UserAgent)
		if err != nil && !station.probeRequired() {
			w.logf("station %d source probe failed; using the profile without a bit-rate cap", station.ID)
			info, err = SourceInfo{}, nil
		}
	}
	if err != nil {
		return err
	}
	effort := DefaultEffort()
	if w.Effort != nil {
		effort = w.Effort()
	}
	plan, err := station.plan(info, effort)
	if err != nil {
		return err
	}
	if w.OnSource != nil {
		w.OnSource(info, plan.Decision)
	}
	return w.capture(ctx, root, station, binary, plan.Args, plan.Ext)
}

func (w *Worker) probeSource(ctx context.Context, source, userAgent string) (SourceInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-rw_timeout", "8000000", "-protocol_whitelist", "http,https,tcp,tls,crypto"}
	args = append(args, userAgentArgs(userAgent)...)
	args = append(args, "-select_streams", "a:0",
		"-show_entries", "stream=codec_name,profile,bit_rate,channels,sample_rate:format=bit_rate", "-of", "json", source)
	cmd := exec.CommandContext(probeCtx, w.ffprobe(), args...)
	output, err := cmd.Output()
	if err != nil {
		return SourceInfo{}, errors.New("source audio probe failed")
	}
	return parseProbe(output)
}

// ParseProbe reads ffprobe JSON output produced with -show_entries
// stream=codec_name,bit_rate,channels,sample_rate:format=bit_rate.
func ParseProbe(data []byte) (SourceInfo, error) { return parseProbe(data) }

var probeProfile = regexp.MustCompile(`^[A-Za-z0-9 ._+-]{1,40}$`)

// parseProbe reads ffprobe JSON output. Implausible numeric values are
// treated as unknown rather than trusted.
func parseProbe(data []byte) (SourceInfo, error) {
	var probe struct {
		Streams []struct {
			Codec      string `json:"codec_name"`
			Profile    string `json:"profile"`
			BitRate    string `json:"bit_rate"`
			Channels   int    `json:"channels"`
			SampleRate string `json:"sample_rate"`
		} `json:"streams"`
		Format struct {
			BitRate string `json:"bit_rate"`
		} `json:"format"`
	}
	if len(data) > 64*1024 || json.Unmarshal(data, &probe) != nil || len(probe.Streams) == 0 {
		return SourceInfo{}, errors.New("source audio probe returned no audio stream")
	}
	stream := probe.Streams[0]
	if !probeCodec.MatchString(stream.Codec) {
		return SourceInfo{}, errors.New("source audio probe returned an invalid codec")
	}
	info := SourceInfo{Codec: stream.Codec}
	if probeProfile.MatchString(stream.Profile) {
		info.Profile = stream.Profile
	}
	for _, value := range []string{stream.BitRate, probe.Format.BitRate} {
		if rate, err := strconv.ParseInt(value, 10, 64); err == nil && rate >= 8000 && rate <= 10000000 {
			info.BitRate = rate
			break
		}
	}
	if stream.Channels >= 1 && stream.Channels <= 16 {
		info.Channels = stream.Channels
	}
	if rate, err := strconv.Atoi(stream.SampleRate); err == nil && rate >= 8000 && rate <= 384000 {
		info.SampleRate = rate
	}
	return info, nil
}

var probeCodec = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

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

// captureArgs builds the FFmpeg arguments of a capture into dir. A custom
// User-Agent is an input (protocol) option, so it goes before -i; FFmpeg's
// http protocol keeps it on redirects and the HLS demuxer uses it for the
// playlist and segment requests.
func captureArgs(station Station, encoding []string, ext, dir string) []string {
	list := filepath.Join(dir, "segments.csv")
	pattern := filepath.Join(dir, "segment-%09d"+ext)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-stats_period", strconv.FormatFloat(progressPeriod.Seconds(), 'f', -1, 64), "-progress", "pipe:1", "-rw_timeout", "15000000", "-protocol_whitelist", "http,https,tcp,tls,crypto"}
	args = append(args, userAgentArgs(station.UserAgent)...)
	// -icy 0: the recorder's own connection asks for no inline ICY titles
	// (the metadata tracker has its own connection), and -map_metadata -1
	// keeps the source's tags (ICY headers, Ogg comments) out of the
	// segments: a title from connect time does not describe a segment. The
	// archive's own tags can be added after these options.
	args = append(args, "-icy", "0", "-i", station.URL, "-map", "0:a:0", "-vn", "-map_metadata", "-1", "-map_metadata:s:a", "-1")
	args = append(args, encoding...)
	args = append(args, interruptionSafeOutput(ext)...)
	args = append(args, "-f", "segment", "-segment_time", strconv.Itoa(station.SegmentSeconds), "-reset_timestamps", "1",
		"-segment_list", list, "-segment_list_type", "csv", pattern)
	return args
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
	cmd := exec.Command(binary, captureArgs(station, encoding, ext, dir)...)
	release := tieToParent(cmd)
	defer release()
	// FFmpeg diagnostics can contain stream URLs or credentials; do not log them.
	progress, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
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
				haveTime = parseErr == nil && micros >= 0 && micros <= maxRunLength.Microseconds()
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
	exited := make(chan struct{})
	go func() {
		<-progressDone
		err := cmd.Wait()
		close(exited)
		done <- err
	}()
	stall := w.stallAfter()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastChange := time.Now()
	var lastSize int64 = -1
	var written writtenAudio
	indexed := newIndexState()
	var clock runClock
	// run.json costs a file and a directory fsync and FFmpeg reports twice a
	// second, so it is saved at most once a checkpointEvery; salvage allows
	// salvageSlack beyond the saved time. The first anchor and a moved one are
	// saved at once, and the latest report when the run ends.
	var saved time.Time
	unsaved := false
	save := func(next runAnchor, first bool) error {
		if err := saveCheckpoint(dir, next, first); err != nil {
			return fmt.Errorf("save run anchor: %w", err)
		}
		saved, unsaved = time.Now(), false
		return nil
	}
	flush := func() error {
		if !unsaved {
			return nil
		}
		return save(clock.anchor, false)
	}
	saveResult := func(result anchorResult) error {
		if result.err != nil {
			return result.err
		}
		first := !clock.ready
		next, changed, err := clock.report(result.at, result.micros)
		if err != nil || !changed {
			return err
		}
		if first || !next.UTC.Equal(clock.anchor.UTC) || time.Since(saved) >= checkpointEvery {
			if err := save(next, first); err != nil {
				return err
			}
		} else {
			unsaved = true
		}
		clock.commit(next)
		if first && w.OnEvent != nil {
			w.OnEvent("recording", nil)
		}
		return nil
	}
	incomplete := false // the final indexing or salvage failed
	defer func() {
		if incomplete {
			if w.unfinished != nil {
				w.unfinished(dir)
			}
		} else if _, err := removeEmptyRun(dir); err != nil {
			w.logf("station %d removing an empty run directory: %v", station.ID, err)
		}
	}()
	// A panic must not leave FFmpeg recording beside its successor, and the
	// run is indexed like one whose final pass failed.
	defer func() {
		if p := recover(); p != nil {
			_ = cmd.Process.Kill() // fails when it has already exited
			<-exited
			incomplete = true
			panic(p) // logged by attempt
		}
	}()
	if w.OnProcess != nil {
		w.OnProcess(cmd.Process.Pid)
		defer w.OnProcess(0)
	}
	if w.OnEvent != nil {
		w.OnEvent("starting", nil)
	}
	// index indexes the closed segments. The final pass of a run retries
	// failed segments regardless of their backoff and, while the database is
	// locked, tries again (see finalRetryDelays and retryBudget), so the last
	// segment of a stopped station is not left for the next start. While recording,
	// indexing never waits for a slot of OASA_INDEX_WORKERS, so the loop
	// keeps reacting to Stop, Apply and stalls; busy segments are indexed at
	// a later tick. The final pass waits for a slot.
	index := func(final bool) {
		if !clock.ready {
			return
		}
		if final {
			// The manifest is read up to the saved time.
			if err := flush(); err != nil {
				w.logf("station %d %v", station.ID, err)
			}
		}
		indexed.force = final
		before := len(indexed.done)
		base := archive.WithoutIndexWait(context.Background())
		delays := []time.Duration(nil)
		if final {
			base = context.Background()
			delays = finalRetryDelays
		}
		err := retryLocked(delays, func() error {
			indexCtx, cancel := context.WithTimeout(base, 30*time.Second)
			defer cancel()
			return indexManifest(indexCtx, w.DB, root, station.ID, dir, w.ffprobe(), indexed, w.finalizer(encoding))
		})
		if err != nil {
			w.logf("station %d indexing finalized segments: %v", station.ID, err)
			incomplete = incomplete || final
		}
		if len(indexed.done) > before && w.OnIndexed != nil {
			w.OnIndexed(station.ID)
		}
	}
	// salvage runs only after FFmpeg has exited, so no file is still written.
	salvage := func() {
		err := retryLocked(finalRetryDelays, func() error {
			salvageCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			return salvageRun(salvageCtx, w.DB, root, station.ID, dir, binary, w.ffprobe())
		})
		if err != nil {
			w.logf("station %d salvaging the end of an interrupted run: %v", station.ID, err)
			incomplete = true
		}
		if w.OnIndexed != nil {
			w.OnIndexed(station.ID)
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
				index(true)
				salvage()
				return anchorErr
			}
			index(true)
			salvage()
			if err == nil {
				return errors.New("stream ended")
			}
			return fmt.Errorf("ffmpeg exited: %w", err)
		case <-ticker.C:
			// Reports that stand still (between two HLS fragments) do not save.
			if time.Since(saved) >= checkpointEvery {
				cause = flush()
			}
			// Segments are indexed only with a settled anchor; at the end
			// of the run the best anchor so far is used.
			if clock.settled {
				index(false)
			}
			size, err := written.measure(dir, ext)
			if err == nil && w.OnProgress != nil {
				w.OnProgress(size)
			}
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
			index(true)
			salvage()
			return err
		}
	}
	index(true)
	salvage()
	return cause
}

// retryEndedRun indexes and salvages an ended run whose final pass failed (a
// long database lock, a broken ffprobe, a full disk) while the station goes on
// recording. It waits 5 s before the first attempt and up to 10 minutes
// between later ones, until one succeeds or the station is stopped; Recover
// tries again at the next start. slot allows one attempt at a time. It reports
// whether the run was indexed.
func (w *Worker) retryEndedRun(ctx context.Context, slot chan struct{}, root string, stationID int64, dir string) (indexed bool) {
	attempt := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = w.panicked(stationID, "indexing an ended run", p)
			}
		}()
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-ctx.Done():
			return ctx.Err()
		}
		attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		return errors.Join(indexManifest(attemptCtx, w.DB, root, stationID, dir, w.ffprobe(), nil, w.finalizer(nil)),
			salvageRun(attemptCtx, w.DB, root, stationID, dir, w.ffmpeg(), w.ffprobe()))
	}
	logged := ""
	for delay := 5 * time.Second; ; delay = min(2*delay, 10*time.Minute) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
		}
		err := attempt()
		if ctx.Err() != nil {
			return false
		}
		if w.OnIndexed != nil {
			w.OnIndexed(stationID)
		}
		if err == nil {
			w.logf("station %d indexed the ended run %s", stationID, filepath.Base(dir))
			return true
		}
		if err.Error() != logged {
			logged = err.Error()
			w.logf("station %d ended run %s is still not indexed: %v", stationID, filepath.Base(dir), err)
		}
	}
}

// interruptionSafeOutput makes FFmpeg hand every packet to the operating
// system instead of holding up to 32 KiB in its own buffer, so a killed FFmpeg
// leaves a readable partial segment. Ogg pages (Opus, Vorbis) are closed every
// 0.5 s, which bounds the loss to about half a second at roughly 0.5 kbit/s of
// extra container overhead. Data in the page cache can still be lost on power
// failure until the segment is closed and synced.
func interruptionSafeOutput(ext string) []string {
	options := "flush_packets=1"
	if ext == ".opus" || ext == ".ogg" {
		options += ":page_duration=500000"
	}
	return []string{"-flush_packets", "1", "-segment_format_options", options}
}

// writtenAudio adds up the audio one capture has written into its run
// directory. Closed segments may be removed (offload, retention, daily source
// cleanup), rewritten or downloaded again while the run goes on, so only the
// growth of each segment beyond its largest size so far counts: the total
// never shrinks and counts nothing twice.
type writtenAudio struct {
	sizes map[string]int64
	total int64
}

func (w *writtenAudio) measure(dir, ext string) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	if w.sizes == nil {
		w.sizes = make(map[string]int64)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != ext || !segmentName.MatchString(name) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			// Removed since the directory was read.
			continue
		}
		if err != nil {
			return 0, err
		}
		if grown := info.Size() - w.sizes[name]; grown > 0 {
			w.sizes[name] = info.Size()
			w.total += grown
		}
	}
	return w.total, nil
}
