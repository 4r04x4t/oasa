package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The /api/manage/ routes: previews, range operations and the job list.
// Every route needs an admin, GET included.

var opIDPattern = regexp.MustCompile(`^op-(tg[0-9]{1,19}|[A-Za-z0-9_-]{24})$`)

type manageRequest struct {
	Kind            string `json:"kind"`
	StationID       int64  `json:"station_id"`
	TargetStationID int64  `json:"target_station_id"`
	Start           string `json:"start"`
	End             string `json:"end"`
	Destination     string `json:"destination"`
	IncludeMetadata bool   `json:"include_metadata"`
	MoveMetadata    bool   `json:"move_metadata"`
	FreeLocal       bool   `json:"free_local"`
	Password        string `json:"password"`
}

func (s *Server) manageAction(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/manage/")
	switch {
	case path == "ops" && r.Method == http.MethodGet:
		s.listOps(w, r)
	case strings.HasPrefix(path, "ops/"):
		s.opAction(w, r, user, strings.TrimPrefix(path, "ops/"))
	case path == "preview" && r.Method == http.MethodPost:
		s.managePreview(w, r)
	case strings.HasPrefix(path, "ranges/") && r.Method == http.MethodPost:
		s.rangeAction(w, r, user, strings.TrimPrefix(path, "ranges/"))
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) managePreview(w http.ResponseWriter, r *http.Request) {
	var request manageRequest
	if decodeJSON(w, r, &request) != nil || request.StationID < 1 {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	ctx := r.Context()
	if request.Kind == "station-delete" {
		preview, err := s.stationDeletePreview(ctx, request.StationID)
		if errors.Is(err, sql.ErrNoRows) {
			failure(w, http.StatusNotFound, "Station not found")
			return
		}
		if err != nil {
			log.Printf("station delete preview: %v", err)
			failure(w, http.StatusInternalServerError, "The preview cannot be prepared")
			return
		}
		jsonResponse(w, http.StatusOK, preview)
		return
	}
	if request.Kind != "range-delete" && request.Kind != "range-reassign" && request.Kind != "range-offload" {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	start, end, err := parseRange(request.Start, request.End, 366*24*time.Hour)
	if err != nil {
		failure(w, http.StatusBadRequest, "Invalid time range")
		return
	}
	if !s.stationExists(r, request.StationID) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	preview, err := s.previewRange(ctx, request.Kind, request.StationID, request.TargetStationID, start, end)
	if err != nil {
		log.Printf("range preview: %v", err)
		failure(w, http.StatusInternalServerError, "The preview cannot be prepared")
		return
	}
	jsonResponse(w, http.StatusOK, preview)
}

func (s *Server) stationExists(r *http.Request, id int64) bool {
	var n int
	return s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM stations WHERE id=?`, id).Scan(&n) == nil && n == 1
}

// rangeAction serves POST /api/manage/ranges/{delete,reassign,offload}.
func (s *Server) rangeAction(w http.ResponseWriter, r *http.Request, user User, action string) {
	kind := map[string]string{"delete": "range-delete", "reassign": "range-reassign", "offload": "range-offload"}[action]
	if kind == "" {
		http.NotFound(w, r)
		return
	}
	var request manageRequest
	if decodeJSON(w, r, &request) != nil || request.StationID < 1 {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	start, end, err := parseRange(request.Start, request.End, 366*24*time.Hour)
	if err != nil {
		failure(w, http.StatusBadRequest, "Invalid time range")
		return
	}
	ctx := r.Context()
	if !s.stationExists(r, request.StationID) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	params := rangeParams{Start: start.Format(time.RFC3339Nano), End: end.Format(time.RFC3339Nano)}
	switch kind {
	case "range-delete":
		params.IncludeMetadata = request.IncludeMetadata
	case "range-reassign":
		if request.TargetStationID == request.StationID {
			failure(w, http.StatusBadRequest, "Choose another target station")
			return
		}
		if err := s.DB.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, request.TargetStationID).Scan(&params.TargetSlug); err != nil {
			failure(w, http.StatusNotFound, "The target station was not found")
			return
		}
		params.TargetStation, params.MoveMetadata = request.TargetStationID, request.MoveMetadata
	case "range-offload":
		if s.Offload == nil || s.Offload.Err != nil || s.Offload.Store == nil {
			failure(w, http.StatusServiceUnavailable, "Offload storage is not configured")
			return
		}
		if request.Destination != "" && request.Destination != s.Offload.Destination {
			failure(w, http.StatusBadRequest, "Only the configured offload destination can be used")
			return
		}
		params.FreeLocal = request.FreeLocal
	}
	for _, station := range []int64{request.StationID, params.TargetStation} {
		if station == 0 {
			continue
		}
		if _, busy, err := underMaintenance(ctx, s.DB, station); err != nil || busy {
			failure(w, http.StatusConflict, "The station is under maintenance; try again when the running operation has finished")
			return
		}
	}
	if err := s.confirmPassword(ctx, user, request.Password); err != nil {
		confirmFailure(w, err)
		return
	}
	preview, err := s.previewRange(ctx, kind, request.StationID, params.TargetStation, start, end)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The preview cannot be prepared")
		return
	}
	if preview["candidates"] == 0 && preview["title_logs"] == 0 && !(kind == "range-delete" && request.IncludeMetadata && preview["metadata_rows"] != 0) {
		preview["detail"] = "Nothing in this range can be deleted"
		if kind != "range-delete" {
			preview["detail"] = "Nothing in this range can be moved"
		}
		jsonResponse(w, http.StatusConflict, preview)
		return
	}
	opID, err := newOpID()
	if err != nil {
		failure(w, http.StatusInternalServerError, "The operation cannot be queued")
		return
	}
	raw, _ := json.Marshal(params)
	kindText, actor := actorOf(user)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The operation cannot be queued")
		return
	}
	defer tx.Rollback()
	err = s.queueOp(ctx, tx, manageOp{ID: opID, Kind: kind, StationID: request.StationID, Target: strconv.FormatInt(params.TargetStation, 10),
		Params: raw, ActorKind: kindText, Actor: actor},
		map[string]any{"start": params.Start, "end": params.End, "candidates": preview["candidates"], "bytes": preview["candidate_bytes"],
			"target_station_id": params.TargetStation, "include_metadata": params.IncludeMetadata, "move_metadata": params.MoveMetadata,
			"free_local": params.FreeLocal})
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("range %s: %v", action, err)
		failure(w, http.StatusInternalServerError, "The operation cannot be queued")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "pending", "op_id": opID})
}

// opJSON is the API form of a job.
func (s *Server) opJSON(r *http.Request, op manageOp) map[string]any {
	var station any
	if op.StationID > 0 {
		var name string
		if s.DB.QueryRowContext(r.Context(), `SELECT name FROM stations WHERE id=?`, op.StationID).Scan(&name) == nil {
			station = name
		}
	}
	var stationID any
	if op.StationID > 0 {
		stationID = op.StationID
	}
	return map[string]any{"id": op.ID, "kind": op.Kind, "station_id": stationID, "station": station, "target": op.Target,
		"status": op.Status, "phase": op.Phase, "progress": op.Progress, "error": op.Error, "actor_kind": op.ActorKind,
		"actor": op.Actor, "created_at": op.CreatedAt, "updated_at": op.UpdatedAt}
}

func (s *Server) listOps(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if value := r.URL.Query().Get("limit"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 200 {
			failure(w, http.StatusBadRequest, "Invalid limit")
			return
		}
		limit = n
	}
	where, args := "", []any{}
	if status := r.URL.Query().Get("status"); status != "" {
		where, args = "WHERE status=?", append(args, status)
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT `+opColumns+` FROM go_manage_ops `+where+` ORDER BY created_at DESC,id DESC LIMIT ?`,
		append(args, limit)...)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The operations cannot be read")
		return
	}
	var ops []manageOp
	for rows.Next() {
		op, err := scanOp(rows)
		if err != nil {
			rows.Close()
			failure(w, http.StatusInternalServerError, "The operations cannot be read")
			return
		}
		ops = append(ops, op)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		failure(w, http.StatusInternalServerError, "The operations cannot be read")
		return
	}
	out := make([]map[string]any, 0, len(ops))
	for _, op := range ops {
		out = append(out, s.opJSON(r, op))
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ops": out, "remote_delete_enabled": s.ArchiveRemoteDelete,
		"offload_configured": s.Offload != nil && s.Offload.Err == nil && s.Offload.Store != nil})
}

// opAction serves GET /api/manage/ops/{id} and POST …/retry and …/cancel.
func (s *Server) opAction(w http.ResponseWriter, r *http.Request, user User, rest string) {
	id, action, _ := strings.Cut(rest, "/")
	if !opIDPattern.MatchString(id) {
		failure(w, http.StatusBadRequest, "Invalid operation")
		return
	}
	ctx := r.Context()
	op, err := loadOp(ctx, s.DB, id)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Operation not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The operation cannot be read")
		return
	}
	kind, actor := actorOf(user)
	switch {
	case action == "" && r.Method == http.MethodGet:
		jsonResponse(w, http.StatusOK, s.opJSON(r, op))
	case action == "retry" && r.Method == http.MethodPost:
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The operation cannot be changed")
			return
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, `UPDATE go_manage_ops SET status='pending',error='',not_before='',updated_at=? WHERE id=? AND status='failed'`,
			stamp(s.clock()), id)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The operation cannot be changed")
			return
		}
		if n, _ := result.RowsAffected(); n != 1 {
			failure(w, http.StatusConflict, "Only a failed operation can be retried")
			return
		}
		action := opActions[op.Kind]
		if err := writeAudit(ctx, tx, s.clock(), auditEntry{ActorKind: kind, Actor: actor, Action: action[0], ObjectKind: action[1],
			ObjectID: opObject(op), OpID: op.ID, Outcome: "confirmed", Details: map[string]any{"retry": true}}); err != nil || tx.Commit() != nil {
			failure(w, http.StatusInternalServerError, "The operation cannot be changed")
			return
		}
		jsonResponse(w, http.StatusOK, map[string]string{"status": "pending"})
	case action == "cancel" && r.Method == http.MethodPost:
		if op.Status == "running" {
			failure(w, http.StatusConflict, "A running operation cannot be cancelled")
			return
		}
		if op.Phase != "" && op.Phase != "maintenance" && op.Phase != "wait" {
			failure(w, http.StatusConflict, "This operation has already changed files; use Retry to finish it")
			return
		}
		if err := s.cancelOp(ctx, op, kind, actor, "Cancelled by "+actor); err != nil {
			if errors.Is(err, errNotCancellable) {
				failure(w, http.StatusConflict, "The operation cannot be cancelled")
				return
			}
			failure(w, http.StatusInternalServerError, "The operation cannot be changed")
			return
		}
		jsonResponse(w, http.StatusOK, map[string]string{"status": "cancelled"})
	default:
		http.NotFound(w, r)
	}
}
