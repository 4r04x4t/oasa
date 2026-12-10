package server

import (
	"context"
	"errors"
	"log"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
)

// RunRecorderIntents reconciles durable commands without doing capture work
// in an HTTP or Telegram request.
func (s *Server) RunRecorderIntents(ctx context.Context) error {
	if s.Recorders == nil {
		return errors.New("recorder manager is not configured")
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := s.reconcileRecorderIntents(ctx); err != nil && ctx.Err() == nil {
			log.Printf("recording intent reconciliation: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Server) reconcileRecorderIntents(ctx context.Context) error {
	// A station in maintenance (identifier rename, deletion) is never
	// started; stopping it is still allowed.
	rows, err := s.DB.QueryContext(ctx, `SELECT station_id,desired,last_attempt,error,
		NOT `+stationActive("go_station_intents.station_id")+` FROM go_station_intents ORDER BY station_id`)
	if err != nil {
		return err
	}
	type intent struct {
		id          int64
		desired     bool
		lastAttempt int64
		message     string
		maintenance bool
	}
	var intents []intent
	for rows.Next() {
		var item intent
		if err := rows.Scan(&item.id, &item.desired, &item.lastAttempt, &item.message, &item.maintenance); err != nil {
			rows.Close()
			return err
		}
		intents = append(intents, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range intents {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if item.desired && item.maintenance {
			continue
		}
		state, _, _ := s.Recorders.Snapshot(item.id)
		active := state != "stopped" && state != "failed" && state != "unavailable"
		if item.desired == active {
			if item.message != "" {
				if _, err := s.DB.ExecContext(ctx, "UPDATE go_station_intents SET error='',last_attempt=0 WHERE station_id=? AND desired=?", item.id, item.desired); err != nil {
					return err
				}
			}
			continue
		}
		if item.lastAttempt > time.Now().Add(-30*time.Second).Unix() {
			continue
		}
		var desired bool
		if err := s.DB.QueryRowContext(ctx, "SELECT desired FROM go_station_intents WHERE station_id=?", item.id).Scan(&desired); err != nil {
			return err
		}
		if desired != item.desired {
			continue
		}
		if item.desired {
			err = s.Recorders.Start(item.id)
		} else {
			stopCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err = s.Recorders.Stop(stopCtx, item.id)
			cancel()
		}
		if err != nil {
			log.Printf("station %d recording control: %v", item.id, err)
			message := "The recorder action failed; retrying"
			if errors.Is(err, recorder.ErrCapacity) {
				message = "Not started: the recorder capacity limit is reached; retrying"
			} else if errors.Is(err, recorder.ErrCapReached) {
				message = "Not started: a data or storage cap is reached; retrying"
			}
			if _, dbErr := s.DB.ExecContext(ctx, `UPDATE go_station_intents SET last_attempt=?,error=?
				WHERE station_id=? AND desired=?`, time.Now().Unix(), message, item.id, item.desired); dbErr != nil {
				return dbErr
			}
		}
	}
	return nil
}
