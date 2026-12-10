package aibudget

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestDailyBudgetReserveRefundAndReset(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(Schema); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 23, 59, 0, 0, time.UTC)
	b := &Budget{DB: db, Daily: 100, Now: func() time.Time { return now }}
	ctx := context.Background()
	r, ok, _, err := b.Reserve(ctx, 60)
	if !ok || err != nil || r.Day != "2026-12-10" || r.Neurons != 60 {
		t.Fatal("first reservation", err)
	}
	_, ok, reset, err := b.Reserve(ctx, 50)
	if ok || err != nil || !reset.Equal(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("over budget: %v %v %v", ok, reset, err)
	}
	if err := b.Refund(ctx, Reservation{Day: r.Day, Neurons: 20}); err != nil {
		t.Fatal(err)
	}
	if status, _ := b.Status(ctx); status.Used != 40 || status.Left != 60 || status.Day != "2026-12-10" {
		t.Fatalf("status=%+v", status)
	}
	if _, ok, _, _ := b.Reserve(ctx, 50); !ok {
		t.Fatal("refunded Neurons are usable")
	}
	if err := b.Exhaust(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _ := b.Status(ctx); status.Left != 0 {
		t.Fatalf("exhausted: %+v", status)
	}
	// A new UTC day starts with the full budget.
	now = now.Add(2 * time.Minute)
	if status, _ := b.Status(ctx); status.Used != 0 || status.Left != 100 {
		t.Fatalf("after reset: %+v", status)
	}
	if _, ok, _, _ := b.Reserve(ctx, 100); !ok {
		t.Fatal("the whole budget is usable")
	}
	if _, _, _, err := b.Reserve(ctx, -1); err == nil {
		t.Fatal("negative amount accepted")
	}
}

func TestSettleRefundsOrBooksTheDifference(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(Schema); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	b := &Budget{DB: db, Daily: 100, Now: func() time.Time { return now }}
	ctx := context.Background()
	r, ok, _, err := b.Reserve(ctx, 50)
	if !ok || err != nil {
		t.Fatal(err)
	}
	if err := b.Settle(ctx, r, 20); err != nil {
		t.Fatal(err)
	}
	if s, _ := b.Status(ctx); s.Used != 20 {
		t.Fatalf("after refund %v", s.Used)
	}
	if err := b.Settle(ctx, Reservation{Day: r.Day, Neurons: 10}, 95); err != nil {
		t.Fatal(err)
	}
	if s, _ := b.Status(ctx); s.Used != 105 || s.Left != 0 {
		t.Fatalf("after booking more %+v", s)
	}
}

// A request reserved before 00:00 UTC and refunded or settled after it
// credits the day it was booked on, so the new day's budget cannot be
// exceeded by late refunds.
func TestRefundAndSettleAfterMidnightGoToTheReservedDay(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(Schema); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 23, 58, 0, 0, time.UTC)
	b := &Budget{DB: db, Daily: 100, Now: func() time.Time { return now }}
	ctx := context.Background()
	old, ok, _, err := b.Reserve(ctx, 40)
	if !ok || err != nil {
		t.Fatal(err)
	}
	oldSettled, ok, _, err := b.Reserve(ctx, 30)
	if !ok || err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 12, 11, 0, 1, 0, 0, time.UTC)
	if _, ok, _, _ := b.Reserve(ctx, 100); !ok {
		t.Fatal("new day budget")
	}
	if err := b.Refund(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := b.Settle(ctx, oldSettled, 10); err != nil {
		t.Fatal(err)
	}
	if s, _ := b.Status(ctx); s.Used != 100 || s.Left != 0 {
		t.Fatalf("new day credited by old refunds: %+v", s)
	}
	if _, ok, _, _ := b.Reserve(ctx, 1); ok {
		t.Fatal("budget exceeded after late refunds")
	}
	var prev float64
	if err := db.QueryRow(`SELECT neurons FROM go_ai_neuron_usage WHERE day='2026-12-10'`).Scan(&prev); err != nil || prev != 10 {
		t.Fatalf("previous day=%v %v", prev, err)
	}
}
