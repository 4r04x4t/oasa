package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
)

// A part of a recording can be uploaded to Archive.org in one step: the clip
// request carries the publication, and the server queues the upload when the
// clip is finished, also when the browser is closed by then. A clip that fails
// is never uploaded.

// checkPublication validates the publication of a clip request and returns the
// HTTP status and message of a refusal, or 0.
func (s *Server) checkPublication(request *publicationRequest, ext string) (int, string) {
	switch {
	case request == nil:
		return 0, ""
	case s.Archive == nil:
		return http.StatusServiceUnavailable, "Archive.org is not configured"
	case !internetarchive.ValidIdentifier(request.ItemID):
		return http.StatusBadRequest, invalidItemIDMessage
	case !request.valid():
		return http.StatusBadRequest, "Invalid publishing details or missing rights confirmation"
	case !archiveAudioExtensions[ext]:
		return http.StatusBadRequest, "The export format is not supported"
	}
	return 0, ""
}

func savePublication(ctx context.Context, tx *sql.Tx, job string, request *publicationRequest, now time.Time) error {
	if request == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO go_export_publish(job_id,item_id,title,description,rights_confirmed_at) VALUES(?,?,?,?,?)`,
		job, request.ItemID, request.Title, request.Description, now.UTC().Format(time.RFC3339Nano))
	return err
}

// publishFinishedClips queues the requested uploads of finished clips. It runs
// with the clip queue, so an upload whose clip was finished just before a crash
// is queued after the next start. A full upload queue is tried again.
func (s *Server) publishFinishedClips(ctx context.Context) error {
	if s.Archive == nil {
		return nil
	}
	for ctx.Err() == nil {
		var job, output string
		var p publicationRequest
		err := s.DB.QueryRowContext(ctx, `SELECT p.job_id,p.item_id,p.title,p.description,COALESCE(e.output_path,'') FROM go_export_publish p
			JOIN export_jobs e ON e.id=p.job_id WHERE e.status='completed' ORDER BY e.created_at,e.id LIMIT 1`).
			Scan(&job, &p.ItemID, &p.Title, &p.Description, &output)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		id, err := randomID(18)
		if err != nil {
			return err
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		stamp := s.clock().Format(time.RFC3339Nano)
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO go_archive_jobs
			(id,export_id,item_id,filename,title,description,status,created_at,updated_at)
			SELECT ?,?,?,?,?,?,'pending',?,? WHERE
			((SELECT count(*) FROM go_archive_jobs WHERE status IN ('pending','uploading','staged','uncertain')) +
			(SELECT count(*) FROM go_archive_segment_jobs WHERE status IN ('pending','uploading','staged','uncertain'))) < 100`,
			id, job, p.ItemID, "oasa-"+id+exportExtension(output), p.Title, p.Description, stamp, stamp)
		var queued int
		if err == nil {
			err = tx.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_jobs WHERE export_id=? AND item_id=?`, job, p.ItemID).Scan(&queued)
		}
		if err == nil && queued > 0 {
			_, err = tx.ExecContext(ctx, `DELETE FROM go_export_publish WHERE job_id=?`, job)
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if queued == 0 {
			return nil // the queue is full
		}
		log.Printf("clip %s: queued for Archive.org item %s", job, p.ItemID)
	}
	return ctx.Err()
}

// requestedPublications lists the uploads whose clip is not finished yet or has
// failed.
func requestedPublications(ctx context.Context, q rowQuerier) ([]map[string]any, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.job_id,p.item_id,p.title,COALESCE(e.station_id,0),e.status FROM go_export_publish p
		JOIN export_jobs e ON e.id=p.job_id ORDER BY e.created_at,e.id LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []map[string]any{}
	for rows.Next() {
		var job, item, title, status string
		var station int64
		if err := rows.Scan(&job, &item, &title, &station, &status); err != nil {
			return nil, err
		}
		list = append(list, map[string]any{"id": job, "item_id": item, "title": title, "station_id": station, "status": status})
	}
	return list, rows.Err()
}
