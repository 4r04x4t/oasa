package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The audit log (go_audit_log) is append-only: it records who asked for and
// who confirmed each management action, how it ended, and the automatic
// deletions of retention and the daily archive. There is no API to change
// or delete it, and it is never pruned. Details never contain passwords,
// tokens or file contents.

type auditEntry struct {
	ActorKind, Actor, Action, ObjectKind, ObjectID, OpID, Outcome string
	Details                                                       map[string]any
}

// forbiddenAuditKey matches detail keys that could carry a secret.
func forbiddenAuditKey(key string) bool {
	key = strings.ToLower(key)
	return strings.Contains(key, "password") || strings.Contains(key, "secret") || strings.Contains(key, "token")
}

// writeAudit appends one audit row through exec, normally inside the
// transaction of the change it describes.
func writeAudit(ctx context.Context, exec sqlExecer, now time.Time, e auditEntry) error {
	for key := range e.Details {
		if forbiddenAuditKey(key) {
			return fmt.Errorf("audit details must not contain %q", key)
		}
	}
	details := []byte("{}")
	if len(e.Details) > 0 {
		var err error
		if details, err = json.Marshal(e.Details); err != nil {
			return err
		}
	}
	if e.ActorKind == "" {
		e.ActorKind = "system"
	}
	if e.Actor == "" {
		e.Actor = "system"
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO go_audit_log(at,actor_kind,actor,action,object_kind,object_id,op_id,outcome,details)
		VALUES(?,?,?,?,?,?,?,?,?)`, now.UTC().Format(time.RFC3339Nano), e.ActorKind, e.Actor, e.Action, e.ObjectKind, e.ObjectID,
		e.OpID, e.Outcome, string(details))
	return err
}

// systemAudit writes a 'system' row outside any transaction; a failure is
// only logged, because it must never stop the deletion it describes.
func (s *Server) systemAudit(ctx context.Context, action, objectKind, objectID string, details map[string]any) {
	if err := writeAudit(ctx, s.DB, s.clock(), auditEntry{ActorKind: "system", Actor: "system", Action: action,
		ObjectKind: objectKind, ObjectID: objectID, Outcome: "completed", Details: details}); err != nil {
		log.Printf("audit log: %v", err)
	}
}

// actorOf names a web user in the audit log.
func actorOf(user User) (string, string) {
	if user.Identifier != "" {
		return "web", user.Identifier
	}
	return "web", "user " + strconv.FormatInt(user.ID, 10)
}

// auditLog serves GET /api/audit?limit=N&before=ID to admins.
func (s *Server) auditLog(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	limit := 100
	if value := r.URL.Query().Get("limit"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 200 {
			failure(w, http.StatusBadRequest, "Invalid limit")
			return
		}
		limit = n
	}
	before := int64(1<<62 - 1)
	if value := r.URL.Query().Get("before"); value != "" {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 1 {
			failure(w, http.StatusBadRequest, "Invalid position")
			return
		}
		before = n
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,at,actor_kind,actor,action,object_kind,object_id,op_id,outcome,details
		FROM go_audit_log WHERE id<? ORDER BY id DESC LIMIT ?`, before, limit+1)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The audit log cannot be read")
		return
	}
	entries := make([]map[string]any, 0)
	var last int64
	more := false
	for rows.Next() {
		var id int64
		var at, kind, actor, action, objectKind, objectID, op, outcome, details string
		if err := rows.Scan(&id, &at, &kind, &actor, &action, &objectKind, &objectID, &op, &outcome, &details); err != nil {
			rows.Close()
			failure(w, http.StatusInternalServerError, "The audit log cannot be read")
			return
		}
		if len(entries) == limit {
			more = true
			break
		}
		var parsed any = map[string]any{}
		if json.Unmarshal([]byte(details), &parsed) != nil {
			parsed = map[string]any{}
		}
		entries = append(entries, map[string]any{"id": id, "at": at, "actor_kind": kind, "actor": actor, "action": action,
			"object_kind": objectKind, "object_id": objectID, "op_id": op, "outcome": outcome, "details": parsed})
		last = id
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		failure(w, http.StatusInternalServerError, "The audit log cannot be read")
		return
	}
	var next any
	if more {
		next = last
	}
	jsonResponse(w, http.StatusOK, map[string]any{"entries": entries, "next_before": next})
}
