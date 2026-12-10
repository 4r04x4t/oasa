// Package aibudget keeps OASA's own daily budget of Cloudflare Workers AI
// Neurons, so free-tier usage stays under the plan's daily allocation. Work
// that needs Neurons reserves its estimated cost before it sends anything;
// when the budget is used up the work waits until 00:00 UTC.
package aibudget

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sync"
	"time"
)

// DefaultDaily is the default daily budget: below the Workers Free plan's
// 10,000 Neurons, leaving a safety margin for estimation errors.
const DefaultDaily = 9500

// Schema is the table the budget is stored in, one row per UTC day.
const Schema = `CREATE TABLE IF NOT EXISTS go_ai_neuron_usage (
  day TEXT PRIMARY KEY, neurons REAL NOT NULL DEFAULT 0 CHECK(neurons >= 0), updated_at TEXT NOT NULL
);`

// Budget is a daily Neuron budget stored in the database, shared by every
// feature that uses Workers AI.
type Budget struct {
	DB    *sql.DB
	Daily float64
	// Now overrides the clock in tests.
	Now func() time.Time
	mu  sync.Mutex
}

// Status is the budget of the current UTC day.
type Status struct {
	Day     string    `json:"day"`
	Used    float64   `json:"used"`
	Limit   float64   `json:"limit"`
	Left    float64   `json:"left"`
	ResetAt time.Time `json:"reset_at"`
}

func (b *Budget) now() time.Time {
	if b.Now != nil {
		return b.Now().UTC()
	}
	return time.Now().UTC()
}

// NextReset is the next 00:00 UTC after t.
func NextReset(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
}

// Status reports today's use.
func (b *Budget) Status(ctx context.Context) (Status, error) {
	now := b.now()
	day := now.Format("2006-01-02")
	var used float64
	err := b.DB.QueryRowContext(ctx, `SELECT neurons FROM go_ai_neuron_usage WHERE day=?`, day).Scan(&used)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Status{}, err
	}
	return Status{Day: day, Used: used, Limit: b.Daily, Left: math.Max(0, b.Daily-used), ResetAt: NextReset(now)}, nil
}

// Reservation is a booking of Neurons on the UTC day it was made. Refunds
// and settlements go back to that day, never to the day they happen on, so a
// request that finishes after 00:00 UTC cannot free up the new day's budget.
type Reservation struct {
	Day     string
	Neurons float64
}

// Reserve books n Neurons for today. It returns false and the time of the
// next reset when the reservation would exceed the daily budget; nothing is
// booked then.
func (b *Budget) Reserve(ctx context.Context, n float64) (Reservation, bool, time.Time, error) {
	if n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return Reservation{}, false, time.Time{}, errors.New("invalid Neuron amount")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	day := now.Format("2006-01-02")
	tx, err := b.DB.BeginTx(ctx, nil)
	if err != nil {
		return Reservation{}, false, time.Time{}, err
	}
	defer tx.Rollback()
	// Writing first takes the database write lock before reading, so two
	// reservations never both pass the check.
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_ai_neuron_usage(day,neurons,updated_at) VALUES(?,0,?) ON CONFLICT(day) DO NOTHING`,
		day, now.Format(time.RFC3339Nano)); err != nil {
		return Reservation{}, false, time.Time{}, err
	}
	var used float64
	if err := tx.QueryRowContext(ctx, `SELECT neurons FROM go_ai_neuron_usage WHERE day=?`, day).Scan(&used); err != nil {
		return Reservation{}, false, time.Time{}, err
	}
	if used+n > b.Daily {
		return Reservation{}, false, NextReset(now), nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_ai_neuron_usage SET neurons=neurons+?,updated_at=? WHERE day=?`,
		n, now.Format(time.RFC3339Nano), day); err != nil {
		return Reservation{}, false, time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return Reservation{}, false, time.Time{}, err
	}
	return Reservation{Day: day, Neurons: n}, true, time.Time{}, nil
}

// Refund returns a whole reservation, for a request the provider refused
// without processing. The Neurons go back to the day they were booked on.
func (b *Budget) Refund(ctx context.Context, r Reservation) error {
	return b.refund(ctx, r.Day, r.Neurons)
}

func (b *Budget) refund(ctx context.Context, day string, n float64) error {
	if n <= 0 || day == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, err := b.DB.ExecContext(ctx, `UPDATE go_ai_neuron_usage SET neurons=max(0,neurons-?),updated_at=? WHERE day=?`,
		n, b.now().Format(time.RFC3339Nano), day)
	return err
}

// Exhaust marks today's budget as used up, when the provider reports that
// the free allocation is gone although OASA's own count says otherwise.
func (b *Budget) Exhaust(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	_, err := b.DB.ExecContext(ctx, `INSERT INTO go_ai_neuron_usage(day,neurons,updated_at) VALUES(?,?,?)
		ON CONFLICT(day) DO UPDATE SET neurons=max(neurons,excluded.neurons),updated_at=excluded.updated_at`,
		now.Format("2006-01-02"), b.Daily, now.Format(time.RFC3339Nano))
	return err
}

// Settle corrects a reservation once the provider reports the real use:
// the difference is refunded or, when the use was higher than estimated,
// booked even past the budget (the work was already done). Both go to the
// day of the reservation.
func (b *Budget) Settle(ctx context.Context, r Reservation, used float64) error {
	if math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || r.Day == "" {
		return nil
	}
	if used <= r.Neurons {
		return b.refund(ctx, r.Day, r.Neurons-used)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, err := b.DB.ExecContext(ctx, `INSERT INTO go_ai_neuron_usage(day,neurons,updated_at) VALUES(?,?,?)
		ON CONFLICT(day) DO UPDATE SET neurons=neurons+excluded.neurons,updated_at=excluded.updated_at`,
		r.Day, used-r.Neurons, b.now().Format(time.RFC3339Nano))
	return err
}
