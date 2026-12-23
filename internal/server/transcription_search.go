package server

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// One search box covers transcript sentences, track titles and programme
// titles. Transcript lines are indexed when their chunk is committed; track
// and programme titles are indexed by RunSearchIndex.

// clipPadding is added before and after a hit when a clip is made of it.
const clipPadding = 3 * time.Second

// maxLLMClip is the longest language model hit (a translated line) that is
// offered as a clip; summaries span whole days or programmes.
const maxLLMClip = 15 * time.Minute

type execQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// indexSearchDoc adds or replaces one searchable text.
func indexSearchDoc(ctx context.Context, q execQuerier, kind, ref string, seq int, station int64, start, end time.Time, text string) error {
	backend, err := searchBackend(ctx, q)
	if err != nil {
		return err
	}
	var id int64
	if err := q.QueryRowContext(ctx, `INSERT INTO go_search_docs(kind,ref,seq,station_id,start_epoch,end_epoch) VALUES(?,?,?,?,?,?)
		ON CONFLICT(kind,ref,seq) DO UPDATE SET station_id=excluded.station_id,start_epoch=excluded.start_epoch,end_epoch=excluded.end_epoch
		RETURNING id`, kind, ref, seq, station, epochSeconds(start), epochSeconds(end)).Scan(&id); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM `+backend+` WHERE rowid=?`, id); err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO `+backend+`(rowid,text) VALUES(?,?)`, id, text)
	return err
}

// deleteSearchDocs removes the texts of one source (a transcript job, a
// track or a programme).
func deleteSearchDocs(ctx context.Context, q execQuerier, kind, ref string) error {
	backend, err := searchBackend(ctx, q)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM `+backend+` WHERE rowid IN (SELECT id FROM go_search_docs WHERE kind=? AND ref=?)`,
		kind, ref); err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `DELETE FROM go_search_docs WHERE kind=? AND ref=?`, kind, ref)
	return err
}

// deleteTitleDocs removes the texts of a station's track titles of [a,b);
// call it before the titles themselves are deleted.
func deleteTitleDocs(ctx context.Context, q execQuerier, station int64, a, b float64) error {
	backend, err := searchBackend(ctx, q)
	if err != nil {
		return err
	}
	const docs = `SELECT id FROM go_search_docs WHERE kind='track' AND ref IN (SELECT CAST(id AS TEXT)
		FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<?)`
	if _, err := q.ExecContext(ctx, `DELETE FROM `+backend+` WHERE rowid IN (`+docs+`)`, station, a, b); err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `DELETE FROM go_search_docs WHERE id IN (`+docs+`)`, station, a, b)
	return err
}

// RunSearchIndex keeps the search index of track and programme titles up to
// date, adds transcript lines stored before the index existed, and removes
// entries whose source was deleted.
func (s *Server) RunSearchIndex(ctx context.Context, interval time.Duration) error {
	if err := s.backfillTranscripts(ctx); err != nil && ctx.Err() == nil {
		log.Printf("search index: %v", err)
	}
	lastCleanup := time.Time{}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if time.Since(lastCleanup) > time.Hour {
			if err := s.cleanupLLMResults(ctx); err != nil && ctx.Err() == nil {
				log.Printf("language model results: %v", err)
			}
			if err := s.cleanupSearchIndex(ctx); err != nil && ctx.Err() == nil {
				log.Printf("search index cleanup: %v", err)
			}
			lastCleanup = time.Now()
		}
		if err := s.indexTitles(ctx); err != nil && ctx.Err() == nil {
			log.Printf("search index: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func stateValue(ctx context.Context, q rowQuerier, key string) (string, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM go_search_state WHERE key=?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

func setStateValue(ctx context.Context, q execQuerier, key, value string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO go_search_state(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// indexTitles indexes new track titles and new or changed programmes, in
// batches, until it has caught up.
func (s *Server) indexTitles(ctx context.Context) error {
	for {
		more, err := s.indexBatch(ctx)
		if err != nil || !more || ctx.Err() != nil {
			return err
		}
	}
}

const searchBatch = 1000

// indexBatch indexes one batch of new tracks and programmes. The database
// handle uses _txlock=immediate, so the transaction holds the write lock
// from BEGIN and only reads and writes the database inside it.
func (s *Server) indexBatch(ctx context.Context) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	more := false
	// Tracks: metadata_logs ids only grow.
	mark, err := stateValue(ctx, tx, "track")
	if err != nil {
		return false, err
	}
	last, _ := strconv.ParseInt(mark, 10, 64)
	type doc struct {
		ref        string
		station    int64
		start, end float64
		text       string
	}
	var docs []doc
	rows, err := tx.QueryContext(ctx, `SELECT id,station_id,timestamp_epoch,COALESCE(duration_sec,0),raw_text FROM metadata_logs
		WHERE id>? AND raw_text<>'' AND no_title=0 AND ignored=0 AND flap=0 ORDER BY id LIMIT ?`, last, searchBatch)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var id, station int64
		var start, duration float64
		var text string
		if err := rows.Scan(&id, &station, &start, &duration, &text); err != nil {
			rows.Close()
			return false, err
		}
		docs = append(docs, doc{strconv.FormatInt(id, 10), station, start, start + math.Max(0, duration), text})
		last = id
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	more = len(docs) == searchBatch
	for _, d := range docs {
		if err := indexSearchDoc(ctx, tx, "track", d.ref, 0, d.station, epochTime(d.start), epochTime(d.end), d.text); err != nil {
			return false, err
		}
	}
	if err := setStateValue(ctx, tx, "track", strconv.FormatInt(last, 10)); err != nil {
		return false, err
	}
	// Programmes change in place, so they are tracked by update time, with
	// the id as a tie-breaker for programmes saved at the same moment.
	mark, err = stateValue(ctx, tx, "programme")
	if err != nil {
		return false, err
	}
	sinceText, sinceIDText, _ := strings.Cut(mark, "|")
	since, _ := strconv.ParseFloat(sinceText, 64)
	sinceID, _ := strconv.ParseInt(sinceIDText, 10, 64)
	docs = docs[:0]
	rows, err = tx.QueryContext(ctx, `SELECT id,station_id,start_epoch,end_epoch,title,subtitle,category,julianday(updated_at) AS changed
		FROM go_epg_programmes WHERE julianday(updated_at)>? OR (julianday(updated_at)=? AND id>?) ORDER BY changed,id LIMIT ?`,
		since, since, sinceID, searchBatch)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var id, station int64
		var start, end, changed float64
		var title, subtitle, category string
		if err := rows.Scan(&id, &station, &start, &end, &title, &subtitle, &category, &changed); err != nil {
			rows.Close()
			return false, err
		}
		text := title
		if subtitle != "" {
			text += " – " + subtitle
		}
		if category != "" {
			text += " (" + category + ")"
		}
		docs = append(docs, doc{strconv.FormatInt(id, 10), station, start, end, text})
		since, sinceID = changed, id
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	more = more || len(docs) == searchBatch
	for _, d := range docs {
		if err := indexSearchDoc(ctx, tx, "programme", d.ref, 0, d.station, epochTime(d.start), epochTime(d.end), d.text); err != nil {
			return false, err
		}
	}
	if err := setStateValue(ctx, tx, "programme", strconv.FormatFloat(since, 'g', -1, 64)+"|"+strconv.FormatInt(sinceID, 10)); err != nil {
		return false, err
	}
	return more, tx.Commit()
}

// backfillTranscripts indexes transcript lines that are not in the index
// (stored before this version, or after the index was rebuilt).
func (s *Server) backfillTranscripts(ctx context.Context) error {
	for ctx.Err() == nil {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT l.job_id,l.seq,j.station_id,l.start_epoch,l.end_epoch,l.text
			FROM go_transcript_lines l JOIN go_transcript_jobs j ON j.id=l.job_id
			WHERE NOT EXISTS (SELECT 1 FROM go_search_docs d WHERE d.kind='transcript' AND d.ref=l.job_id AND d.seq=l.seq) LIMIT ?`, searchBatch)
		if err != nil {
			tx.Rollback()
			return err
		}
		type line struct {
			job        string
			seq        int
			station    int64
			start, end float64
			text       string
		}
		var lines []line
		for rows.Next() {
			var l line
			if err := rows.Scan(&l.job, &l.seq, &l.station, &l.start, &l.end, &l.text); err != nil {
				rows.Close()
				tx.Rollback()
				return err
			}
			lines = append(lines, l)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			tx.Rollback()
			return err
		}
		for _, l := range lines {
			if err := indexSearchDoc(ctx, tx, "transcript", l.job, l.seq, l.station, epochTime(l.start), epochTime(l.end), l.text); err != nil {
				tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if len(lines) < searchBatch {
			return nil
		}
	}
	return ctx.Err()
}

// cleanupSearchIndex removes entries whose transcript, track or programme
// no longer exists (deleted stations, retention, replaced programmes), and
// corrects the station of titles that an earlier version moved without it.
func (s *Server) cleanupSearchIndex(ctx context.Context) error {
	backend, err := searchBackend(ctx, s.DB)
	if err != nil {
		return err
	}
	orphans := `SELECT id FROM go_search_docs d WHERE
		(d.kind='transcript' AND NOT EXISTS (SELECT 1 FROM go_transcript_lines l WHERE l.job_id=d.ref AND l.seq=d.seq)) OR
		(d.kind='track' AND NOT EXISTS (SELECT 1 FROM metadata_logs m WHERE m.id=CAST(d.ref AS INTEGER) AND m.ignored=0 AND m.flap=0)) OR
		(d.kind='programme' AND NOT EXISTS (SELECT 1 FROM go_epg_programmes p WHERE p.id=CAST(d.ref AS INTEGER))) OR
		(d.kind='llm' AND NOT EXISTS (SELECT 1 FROM go_llm_results r WHERE r.id=CAST(d.ref AS INTEGER)))`
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+backend+` WHERE rowid IN (`+orphans+`)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_search_docs WHERE id IN (`+orphans+`)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_search_docs SET station_id=m.station_id FROM metadata_logs m
		WHERE go_search_docs.kind='track' AND m.id=CAST(go_search_docs.ref AS INTEGER) AND m.station_id<>go_search_docs.station_id`); err != nil {
		return err
	}
	return tx.Commit()
}

// searchQuery is a validated search request.
type searchQuery struct {
	Text     string
	Station  int64
	From, To time.Time
	Limit    int
}

type snippetPart struct {
	Text  string `json:"text"`
	Match bool   `json:"match"`
}

type searchHit struct {
	Kind        string        `json:"kind"`
	StationID   int64         `json:"station_id"`
	StationName string        `json:"station_name"`
	StartTime   string        `json:"start_time"`
	EndTime     string        `json:"end_time"`
	Snippet     string        `json:"snippet"`
	Parts       []snippetPart `json:"parts"`
	JobID       string        `json:"job_id,omitempty"`
	Score       float64       `json:"score"`
	TimelineURL string        `json:"timeline_url"`
	Clip        struct {
		StationID int64  `json:"station_id"`
		StartTime string `json:"start_time"`
		EndTime   string `json:"end_time"`
	} `json:"clip"`
	start, end time.Time
}

var errSearchQuery = errors.New("invalid search")

// matchExpression turns user text into a safe full-text query: every word
// (letters and digits only) must occur; words of three or more characters
// also match as prefixes, which suits Hungarian word endings.
func matchExpression(text, backend string) (string, error) {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if len(words) == 0 || len(words) > 10 || len(text) > 200 {
		return "", errSearchQuery
	}
	terms := make([]string, 0, len(words))
	for _, word := range words {
		if len(word) > 64 {
			return "", errSearchQuery
		}
		switch {
		case len([]rune(word)) < 3:
			terms = append(terms, `"`+word+`"`)
		case backend == searchFTS5:
			terms = append(terms, `"`+word+`"*`)
		default:
			terms = append(terms, `"`+word+`*"`)
		}
	}
	return strings.Join(terms, " "), nil
}

// searchIndex runs a search, best matches first (BM25), then newest first.
func searchIndex(ctx context.Context, q rowQuerier, query searchQuery) ([]searchHit, error) {
	backend, err := searchBackend(ctx, q)
	if err != nil {
		return nil, err
	}
	match, err := matchExpression(query.Text, backend)
	if err != nil {
		return nil, err
	}
	if query.Limit <= 0 || query.Limit > 100 {
		query.Limit = 20
	}
	var rank, snippet string
	limit := query.Limit
	if backend == searchFTS5 {
		rank, snippet = "bm25("+backend+")", "snippet("+backend+",0,char(2),char(3),'…',16)"
	} else {
		// FTS4 has no built-in ranking: rank matchinfo in Go.
		rank, snippet = "matchinfo("+backend+",'pcnalx')", "snippet("+backend+",char(2),char(3),'…',0,16)"
		limit = 2000
	}
	where := []string{backend + " MATCH ?"}
	args := []any{match}
	if query.Station > 0 {
		where = append(where, "d.station_id=?")
		args = append(args, query.Station)
	}
	if !query.From.IsZero() {
		where = append(where, "d.end_epoch>=?")
		args = append(args, epochSeconds(query.From))
	}
	if !query.To.IsZero() {
		where = append(where, "d.start_epoch<?")
		args = append(args, epochSeconds(query.To))
	}
	// FTS4 ranks in Go, so the candidates are the newest matches; without
	// an order, SQLite would return the oldest documents first.
	order := " ORDER BY d.start_epoch DESC"
	if backend == searchFTS5 {
		order = " ORDER BY " + rank + ",d.start_epoch DESC"
	}
	args = append(args, limit)
	// CROSS JOIN fixes the order of the loops: starting from the station or the
	// times, SQLite would match the text once for every entry of the station.
	// The entries of a deleted station stay until the next cleanup; the join
	// with its row leaves them out at once.
	rows, err := q.QueryContext(ctx, `SELECT d.kind,d.ref,d.station_id,s.name,d.start_epoch,d.end_epoch,`+snippet+`,`+rank+`
		FROM `+backend+` CROSS JOIN go_search_docs d ON d.id=`+backend+`.rowid CROSS JOIN stations s ON s.id=d.station_id
		WHERE `+strings.Join(where, " AND ")+order+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []searchHit
	for rows.Next() {
		var hit searchHit
		var ref, snippetText string
		var start, end float64
		var rankValue any
		if err := rows.Scan(&hit.Kind, &ref, &hit.StationID, &hit.StationName, &start, &end, &snippetText, &rankValue); err != nil {
			return nil, err
		}
		switch value := rankValue.(type) {
		case float64:
			hit.Score = -value
		case []byte:
			hit.Score = bm25FromMatchinfo(value)
		}
		if hit.Kind == "transcript" {
			hit.JobID = ref
		}
		hit.start, hit.end = epochTime(start), epochTime(end)
		hit.Snippet, hit.Parts = snippetParts(snippetText)
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].start.After(hits[j].start)
	})
	if len(hits) > query.Limit {
		hits = hits[:query.Limit]
	}
	for i := range hits {
		hits[i].fillLinks()
	}
	return hits, nil
}

// fillLinks sets the times, the timeline link and the clip range of a hit.
func (h *searchHit) fillLinks() {
	end := h.end
	if !end.After(h.start) {
		// A track title without a known length: a minute of audio.
		end = h.start.Add(time.Minute)
	}
	h.StartTime, h.EndTime = h.start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano)
	params := url.Values{"station": {strconv.FormatInt(h.StationID, 10)}, "date": {h.start.UTC().Format("2006-01-02")},
		"t": {h.start.UTC().Truncate(time.Second).Format(time.RFC3339)}}
	h.TimelineURL = "/?" + params.Encode()
	if h.Kind == "llm" && end.Sub(h.start) > maxLLMClip {
		// A summary covers a whole day or programme, so the matching
		// sentence has no time of its own: no clip is offered (empty clip
		// times), and the timeline opens at the range's start.
		return
	}
	clipEnd := end.Add(clipPadding)
	if clipEnd.Sub(h.start) > 12*time.Hour {
		clipEnd = h.start.Add(12 * time.Hour)
	}
	h.Clip.StationID = h.StationID
	h.Clip.StartTime = h.start.Add(-clipPadding).UTC().Format(time.RFC3339Nano)
	h.Clip.EndTime = clipEnd.UTC().Format(time.RFC3339Nano)
}

// snippetParts splits a snippet marked with \x02 and \x03 into plain text
// and parts that say which words matched.
func snippetParts(marked string) (string, []snippetPart) {
	var parts []snippetPart
	var plain strings.Builder
	match := false
	for len(marked) > 0 {
		next := strings.IndexAny(marked, "\x02\x03")
		text := marked
		if next >= 0 {
			text = marked[:next]
		}
		if text != "" {
			parts = append(parts, snippetPart{Text: text, Match: match})
			plain.WriteString(text)
		}
		if next < 0 {
			break
		}
		match = marked[next] == '\x02'
		marked = marked[next+1:]
	}
	return plain.String(), parts
}

// bm25FromMatchinfo computes Okapi BM25 (k1=1.2, b=0.75) from an FTS4
// matchinfo 'pcnalx' blob of a one-column table; higher is better.
func bm25FromMatchinfo(blob []byte) float64 {
	if len(blob)%4 != 0 || len(blob) < 20 {
		return 0
	}
	values := make([]float64, len(blob)/4)
	for i := range values {
		values[i] = float64(binary.NativeEndian.Uint32(blob[i*4:]))
	}
	phrases, columns, rows := int(values[0]), int(values[1]), values[2]
	if columns != 1 || len(values) < 5+3*phrases {
		return 0
	}
	average, length := math.Max(values[3], 1), values[4]
	const k1, b = 1.2, 0.75
	var score float64
	for i := 0; i < phrases; i++ {
		tf, docs := values[5+3*i], values[7+3*i]
		idf := math.Log((rows-docs+0.5)/(docs+0.5) + 1)
		score += idf * tf * (k1 + 1) / (tf + k1*(1-b+b*length/average))
	}
	return score
}

// parseSearchTime accepts RFC3339 or a UTC date (YYYY-MM-DD).
func parseSearchTime(value string, endOfDay bool) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if day, err := time.Parse("2006-01-02", value); err == nil {
		if endOfDay {
			return day.AddDate(0, 0, 1), nil
		}
		return day, nil
	}
	return time.Parse(time.RFC3339Nano, value)
}

// searchAPI serves GET /api/search?q=&station=&from=&to=&limit=.
func (s *Server) searchAPI(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	query := searchQuery{Text: strings.TrimSpace(values.Get("q"))}
	var err error
	if station := values.Get("station"); station != "" {
		if query.Station, err = strconv.ParseInt(station, 10, 64); err != nil || query.Station <= 0 {
			failure(w, http.StatusBadRequest, "Invalid search: use 1 to 10 words and valid station and dates")
			return
		}
	}
	from, err1 := parseSearchTime(values.Get("from"), false)
	to, err2 := parseSearchTime(values.Get("to"), true)
	if err1 != nil || err2 != nil {
		failure(w, http.StatusBadRequest, "Invalid search: use 1 to 10 words and valid station and dates")
		return
	}
	query.From, query.To = from, to
	if limit := values.Get("limit"); limit != "" {
		query.Limit, _ = strconv.Atoi(limit)
	}
	hits, err := searchIndex(r.Context(), s.DB, query)
	if errors.Is(err, errSearchQuery) {
		failure(w, http.StatusBadRequest, "Invalid search: use 1 to 10 words and valid station and dates")
		return
	}
	if err != nil {
		log.Printf("search: %v", err)
		failure(w, http.StatusInternalServerError, "The search failed")
		return
	}
	if hits == nil {
		hits = []searchHit{}
	}
	backend, _ := searchBackend(r.Context(), s.DB)
	jsonResponse(w, http.StatusOK, map[string]any{"hits": hits, "index": strings.TrimPrefix(backend, "go_search_")})
}

// pruneLLMSearchDocs removes the search entries of language model results
// that no longer exist.
func pruneLLMSearchDocs(ctx context.Context, q execQuerier) error {
	backend, err := searchBackend(ctx, q)
	if err != nil {
		return err
	}
	orphans := `SELECT id FROM go_search_docs d WHERE d.kind='llm'
		AND NOT EXISTS (SELECT 1 FROM go_llm_results r WHERE r.id=CAST(d.ref AS INTEGER))`
	if _, err := q.ExecContext(ctx, `DELETE FROM `+backend+` WHERE rowid IN (`+orphans+`)`); err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `DELETE FROM go_search_docs WHERE id IN (`+orphans+`)`)
	return err
}
