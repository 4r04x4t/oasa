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
	if ok, _, err := b.Reserve(ctx, 60); !ok || err != nil {
		t.Fatal("first reservation", err)
	}
	ok, reset, err := b.Reserve(ctx, 50)
	if ok || err != nil || !reset.Equal(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("over budget: %v %v %v", ok, reset, err)
	}
	if err := b.Refund(ctx, 20); err != nil {
		t.Fatal(err)
	}
	if status, _ := b.Status(ctx); status.Used != 40 || status.Left != 60 || status.Day != "2026-12-10" {
		t.Fatalf("status=%+v", status)
	}
	if ok, _, _ := b.Reserve(ctx, 50); !ok {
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
	if ok, _, _ := b.Reserve(ctx, 100); !ok {
		t.Fatal("the whole budget is usable")
	}
	if _, _, err := b.Reserve(ctx, -1); err == nil {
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
	if ok, _, err := b.Reserve(ctx, 50); !ok || err != nil {
		t.Fatal(err)
	}
	if err := b.Settle(ctx, 50, 20); err != nil {
		t.Fatal(err)
	}
	if s, _ := b.Status(ctx); s.Used != 20 {
		t.Fatalf("after refund %v", s.Used)
	}
	if err := b.Settle(ctx, 10, 95); err != nil {
		t.Fatal(err)
	}
	if s, _ := b.Status(ctx); s.Used != 105 || s.Left != 0 {
		t.Fatalf("after booking more %+v", s)
	}
}
