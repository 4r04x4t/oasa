package server

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
)

func safeCSV(value string) string {
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if strings.HasPrefix(value, "\t") || strings.HasPrefix(value, "\r") || strings.HasPrefix(value, "\n") ||
		trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + value
	}
	return value
}

// exportTracks serves a station's observed titles as TXT, CSV or JSON,
// optionally for one UTC day. Every format has the computed end of each
// title. TXT leaves out ignored titles and writes "-" for a "no title"
// entry; CSV and JSON keep every row with its flags. format=tracklist and
// format=timestamps (with a date) serve the day's title log, as
// /api/stations/{id}/metadata-log does. Files are named
// <slug>-<YYYY-MM-DD or all>-tracks.<ext> (title logs
// <slug>-YYYY-MM-DD-<format>.txt); ?bom=1 adds a UTF-8 BOM to the text
// formats, for Windows Notepad.
func (s *Server) exportTracks(w http.ResponseWriter, r *http.Request) {
	id, err := stationID(r)
	format := r.URL.Query().Get("format")
	if err != nil || (format != "txt" && format != "csv" && format != "json" &&
		format != metadata.FormatTracklist && format != metadata.FormatTimestamps) {
		failure(w, http.StatusBadRequest, "Invalid station or format")
		return
	}
	if format == metadata.FormatTracklist || format == metadata.FormatTimestamps {
		s.exportTitleLog(w, r, id, format)
		return
	}
	from, to := time.Unix(0, 0).UTC(), time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	if date := r.URL.Query().Get("date"); date != "" {
		start, err := time.Parse("2006-01-02", date)
		if err != nil {
			failure(w, http.StatusBadRequest, "Invalid date")
			return
		}
		from, to = start, start.Add(24*time.Hour)
	}
	var slug string
	if err := s.DB.QueryRowContext(r.Context(), "SELECT slug FROM stations WHERE id=?", id).Scan(&slug); errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	} else if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be read")
		return
	}
	// Loaded once per request, not per row.
	zone, loc, err := loadStationZone(r.Context(), s.DB, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be read")
		return
	}
	rows, more, err := loadTracks(r.Context(), s.DB, id, from, to, 10000)
	if err == nil && more {
		failure(w, http.StatusRequestEntityTooLarge, "The track list is too large; choose a single day")
		return
	}
	if err == nil {
		err = fillTrackEnds(r.Context(), s.DB, id, rows, s.clock())
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	var content bytes.Buffer
	switch format {
	case "json":
		list := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			item := row.json()
			item["local_time"] = epochTime(row.Epoch).In(loc).Format(time.RFC3339)
			list = append(list, item)
		}
		if err := json.NewEncoder(&content).Encode(map[string]any{"station_id": id, "time_zone": zone, "tracks": list}); err != nil {
			failure(w, http.StatusInternalServerError, "The track list cannot be generated")
			return
		}
	case "csv":
		writer := csv.NewWriter(&content)
		_ = writer.Write([]string{"timestamp", "artist", "title", "raw_text", "local_time", "time_zone", "end_time", "duration_sec", "flags"})
		for _, row := range rows {
			local := epochTime(row.Epoch).In(loc).Format(time.RFC3339)
			end, duration := "", ""
			if row.End > row.Epoch {
				end = epochTime(row.End).UTC().Format(time.RFC3339Nano)
				duration = strconv.FormatFloat(row.End-row.Epoch, 'f', 3, 64)
			}
			_ = writer.Write([]string{safeCSV(row.Stamp), safeCSV(row.Artist), safeCSV(row.Title), safeCSV(row.Raw), safeCSV(local),
				safeCSV(zone), end, duration, row.flags()})
		}
		writer.Flush()
		if writer.Error() != nil {
			failure(w, http.StatusInternalServerError, "The track list cannot be generated")
			return
		}
	default:
		for _, row := range rows {
			if row.Ignored {
				continue
			}
			// Older rows may hold control characters, tabs or line breaks:
			// one line per title whatever the row holds.
			text := metadata.DisplayText(row.Raw, row.Artist, row.Title)
			if row.NoTitle || text == "" {
				text = "-"
			}
			content.WriteString(stationStamp(epochTime(row.Epoch), loc, true) + " " + text + "\n")
		}
	}
	if content.Len() > 16*1024*1024 {
		failure(w, http.StatusRequestEntityTooLarge, "The track list is too large; choose a single day")
		return
	}
	switch format {
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	case "json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	default:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	day := r.URL.Query().Get("date")
	if day == "" {
		day = "all"
	}
	writeTrackFile(w, r, slug+"-"+day+"-tracks."+format, content.Bytes(), format != "json")
}

// exportTitleLog serves the track export's tracklist and timestamps
// formats: the day's title log rendered from the database.
func (s *Server) exportTitleLog(w http.ResponseWriter, r *http.Request, id int64, format string) {
	if r.URL.Query().Get("date") == "" {
		failure(w, http.StatusBadRequest, "Invalid date")
		return
	}
	file, err := stationTitleLog(r.Context(), s.DB, id, r.URL.Query().Get("date"), format)
	switch {
	case errors.Is(err, errBadTitleLogDate):
		failure(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, sql.ErrNoRows):
		failure(w, http.StatusNotFound, "Station not found")
		return
	case errors.Is(err, errTitleLogTooLarge):
		failure(w, http.StatusRequestEntityTooLarge, "The title log is too large")
		return
	case err != nil:
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writeTrackFile(w, r, file.Name, file.Content, true)
}

// writeTrackFile sends a track download as an attachment named name, with
// a UTF-8 BOM first when the request has ?bom=1 and text is set.
func writeTrackFile(w http.ResponseWriter, r *http.Request, name string, body []byte, text bool) {
	if text && r.URL.Query().Get("bom") == "1" {
		body = append([]byte("\xef\xbb\xbf"), body...)
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(body)
}
