package server

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"errors"
	"net/http"
	"strings"
	"time"
)

func safeCSV(value string) string {
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if strings.HasPrefix(value, "\t") || strings.HasPrefix(value, "\r") || strings.HasPrefix(value, "\n") ||
		trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + value
	}
	return value
}

func (s *Server) exportTracks(w http.ResponseWriter, r *http.Request) {
	id, err := stationID(r)
	format := r.URL.Query().Get("format")
	if err != nil || (format != "txt" && format != "csv") {
		failure(w, http.StatusBadRequest, "Invalid station or format")
		return
	}
	query := `SELECT timestamp,timestamp_epoch,COALESCE(artist,''),COALESCE(title,''),raw_text FROM metadata_logs WHERE station_id=?`
	args := []any{id}
	if date := r.URL.Query().Get("date"); date != "" {
		start, err := time.Parse("2006-01-02", date)
		if err != nil {
			failure(w, http.StatusBadRequest, "Invalid date")
			return
		}
		query += " AND timestamp_epoch>=? AND timestamp_epoch<?"
		args = append(args, start.Unix(), start.Add(24*time.Hour).Unix())
	}
	query += " ORDER BY timestamp_epoch,id LIMIT 10001"
	var exists int
	if err := s.DB.QueryRowContext(r.Context(), "SELECT 1 FROM stations WHERE id=?", id).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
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
	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	defer rows.Close()
	var content bytes.Buffer
	writer := csv.NewWriter(&content)
	if format == "csv" {
		if err := writer.Write([]string{"timestamp", "artist", "title", "raw_text", "local_time", "time_zone"}); err != nil {
			failure(w, http.StatusInternalServerError, "The track list cannot be generated")
			return
		}
	}
	count := 0
	for rows.Next() {
		count++
		if count > 10000 || content.Len() > 16*1024*1024 {
			failure(w, http.StatusRequestEntityTooLarge, "The track list is too large; choose a single day")
			return
		}
		var stamp, artist, title, raw string
		var epoch float64
		if err := rows.Scan(&stamp, &epoch, &artist, &title, &raw); err != nil {
			failure(w, http.StatusInternalServerError, "The track list cannot be read")
			return
		}
		if format == "csv" {
			local := epochTime(epoch).In(loc).Format(time.RFC3339)
			if err := writer.Write([]string{safeCSV(stamp), safeCSV(artist), safeCSV(title), safeCSV(raw), safeCSV(local), safeCSV(zone)}); err != nil {
				failure(w, http.StatusInternalServerError, "The track list cannot be generated")
				return
			}
			writer.Flush()
			if writer.Error() != nil {
				failure(w, http.StatusInternalServerError, "The track list cannot be generated")
				return
			}
		} else {
			line := strings.NewReplacer("\r", " ", "\n", " ").Replace(stationStamp(epochTime(epoch), loc, true) + " " + raw)
			content.WriteString(line + "\n")
		}
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	if content.Len() > 16*1024*1024 {
		failure(w, http.StatusRequestEntityTooLarge, "The track list is too large; choose a single day")
		return
	}
	if format == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("Content-Disposition", `attachment; filename="tracks.`+format+`"`)
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(content.Bytes())
}
