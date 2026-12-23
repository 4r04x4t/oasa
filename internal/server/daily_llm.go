package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// Summaries and translations beside the day file. scanLateTranscripts,
// which runs only for rules with the late_transcripts opt-in (and, for a
// rule that publishes on Archive.org, only with the stored rights
// confirmation), also writes the day's latest summary as
// <item>-summary.txt and each translated transcript as
// <item>-transcript.<lang>.txt. They go through writeTextRevision like the
// transcript: a new revision only when the content changed, uploaded into
// the day's item by the paced Archive.org queue and copied to the rule's
// destinations with the same duplicate checks.

// daySummaryText is the day's latest summary, in the station's summary
// language when there is one, or "".
func (s *Server) daySummaryText(ctx context.Context, station int64, day string) (string, string, error) {
	lang := summaryLanguage(ctx, s.DB, station, s.Language)
	var text, got string
	err := s.DB.QueryRowContext(ctx, `SELECT text,lang FROM go_llm_results WHERE kind='summary' AND ref=?
		ORDER BY lang=? DESC,created_at DESC,id DESC LIMIT 1`, "day:"+strconv.FormatInt(station, 10)+":"+day, lang).Scan(&text, &got)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(text), got, nil
}

// dayTranslations returns the day's translated transcript lines by
// language. A translation of the whole day wins over the translations of the
// transcript jobs it was made from. Jobs finished after it (and one that it
// has no line of, because it finished while the day was being translated) add
// their own translation, which replaces the day's lines in their range. Lines of
// a transcript that a newer one has replaced are left out.
// Without a translation of the whole day the translations of the day's jobs
// are combined, keeping only the lines that start inside the day.
func dayTranslations(ctx context.Context, q rowQuerier, station int64, day string, start, end time.Time) (map[string][]transcribe.TimedLine, error) {
	dayRef := "day:" + strconv.FormatInt(station, 10) + ":" + day
	current, err := currentTranscripts(ctx, q, station, start, end)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT r.ref,r.lang,r.text,r.created_at,COALESCE(j.start_time,''),COALESCE(j.end_time,''),COALESCE(j.updated_at,'')
		FROM go_llm_results r LEFT JOIN go_transcript_jobs j ON j.id=substr(r.ref,5)
		WHERE r.kind='translation' AND (r.ref=? OR r.ref IN
		(SELECT 'job:'||d.id FROM go_transcript_jobs d WHERE d.station_id=? AND d.start_time<? AND d.end_time>?))
		ORDER BY r.created_at DESC,r.id DESC`, dayRef, station, end.UTC().Format(time.RFC3339Nano), start.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	type key struct{ ref, lang string }
	type part struct {
		job   string
		lines []transcribe.TimedLine
		// at is when a whole-day translation was made or a job was finished.
		from, to, at time.Time
	}
	seen := map[key]bool{}
	whole := map[string]part{}
	parts := map[string][]part{}
	for rows.Next() {
		var ref, lang, text, created, from, to, finished string
		if err := rows.Scan(&ref, &lang, &text, &created, &from, &to, &finished); err != nil {
			rows.Close()
			return nil, err
		}
		if seen[key{ref, lang}] || !llm.ValidLanguage(lang) {
			continue
		}
		seen[key{ref, lang}] = true
		lines, err := parseSegments(text)
		if err != nil {
			continue
		}
		if ref == dayRef {
			at, _ := time.Parse(time.RFC3339Nano, created)
			whole[lang] = part{lines: lines, at: at}
			continue
		}
		p := part{job: strings.TrimPrefix(ref, "job:")}
		p.from, _ = time.Parse(time.RFC3339Nano, from)
		p.to, _ = time.Parse(time.RFC3339Nano, to)
		p.at, _ = time.Parse(time.RFC3339Nano, finished)
		for _, line := range lines {
			if !line.Start.Before(start) && line.Start.Before(end) && current(p.job, line.Start) {
				p.lines = append(p.lines, line)
			}
		}
		if len(p.lines) > 0 {
			parts[lang] = append(parts[lang], p)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string][]transcribe.TimedLine{}
	for lang, w := range whole {
		out[lang] = w.lines
	}
	for lang, jobs := range parts {
		w, translated := whole[lang]
		rest := w.lines
		var lines []transcribe.TimedLine
		for _, p := range jobs {
			owned := func(line transcribe.TimedLine) bool {
				return !line.Start.Before(p.from) && line.Start.Before(p.to) && current(p.job, line.Start)
			}
			if translated && !p.at.After(w.at) && slices.ContainsFunc(w.lines, owned) {
				continue
			}
			lines = append(lines, p.lines...)
			rest = slices.DeleteFunc(slices.Clone(rest), owned)
		}
		if len(lines) == 0 {
			continue
		}
		sort.SliceStable(lines, func(i, j int) bool { return lines[i].Start.Before(lines[j].Start) })
		var kept []transcribe.TimedLine
		for _, line := range lines {
			if n := len(kept); n > 0 && kept[n-1].Start.Equal(line.Start) {
				continue
			}
			kept = append(kept, line)
		}
		kept = append(kept, rest...)
		sort.SliceStable(kept, func(i, j int) bool { return kept[i].Start.Before(kept[j].Start) })
		out[lang] = kept
	}
	return out, nil
}

// currentTranscripts returns a function that reports whether the published
// transcript of a day (Server.dayTranscript) takes the time at from a job: no
// newer completed job covers it.
func currentTranscripts(ctx context.Context, q rowQuerier, station int64, start, end time.Time) (func(job string, at time.Time) bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,start_time,end_time FROM go_transcript_jobs WHERE station_id=? AND status='completed'
		AND start_time<? AND end_time>? ORDER BY created_at DESC,id DESC`, station, end.UTC().Format(time.RFC3339Nano), start.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type cover struct {
		job string
		interval
	}
	var covers []cover
	for rows.Next() {
		var c cover
		var from, to string
		if err := rows.Scan(&c.job, &from, &to); err != nil {
			return nil, err
		}
		c.from, _ = time.Parse(time.RFC3339Nano, from)
		c.to, _ = time.Parse(time.RFC3339Nano, to)
		covers = append(covers, c)
	}
	return func(job string, at time.Time) bool {
		for _, c := range covers {
			if c.job == job {
				break
			}
			if !at.Before(c.from) && at.Before(c.to) {
				return false
			}
		}
		return true
	}, rows.Err()
}

// writeDayLLMFiles writes the day's summary and translated transcripts
// beside the day file (see the comment at the top). The caller has checked
// the late_transcripts opt-in and the rights confirmation.
func (s *Server) writeDayLLMFiles(ctx context.Context, station int64, stationName, day, item string, start time.Time) error {
	summary, lang, err := s.daySummaryText(ctx, station, day)
	if err != nil {
		return err
	}
	if summary != "" {
		var b strings.Builder
		fmt.Fprintf(&b, "%s – %s (UTC): summary (%s)\n", stationName, day, llm.LanguageName(lang))
		b.WriteString("Machine-generated from the transcripts, programmes and titles; it can contain errors.\n\n")
		b.WriteString(summary)
		b.WriteString("\n")
		if _, err := s.writeTextRevision(ctx, station, day, "summary", "day", item+"-summary.txt", []byte(b.String())); err != nil {
			return err
		}
	}
	translations, err := dayTranslations(ctx, s.DB, station, day, start, start.AddDate(0, 0, 1))
	if err != nil {
		return err
	}
	languages := make([]string, 0, len(translations))
	for lang := range translations {
		languages = append(languages, lang)
	}
	sort.Strings(languages)
	for _, lang := range languages {
		lines := translations[lang]
		if len(lines) == 0 {
			continue
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s – %s (UTC): transcript, machine translation to %s\n", stationName, day, llm.LanguageName(lang))
		b.WriteString("Generated by speech recognition and machine translation; it can contain errors. Times are UTC.\n\n")
		for _, line := range lines {
			fmt.Fprintf(&b, "%s  %s\n", line.Start.UTC().Format("15:04:05"), strings.Join(strings.Fields(line.Text), " "))
		}
		name := item + "-transcript." + lang + ".txt"
		if _, err := s.writeTextRevision(ctx, station, day, "translation", "day", name, []byte(b.String())); err != nil {
			return err
		}
	}
	return nil
}
