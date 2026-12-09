package server

import "testing"

func TestStorageLock(t *testing.T) {
	dir := t.TempDir()
	first, err := AcquireLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := AcquireLock(dir); err == nil {
		ReleaseLock(second)
		ReleaseLock(first)
		t.Fatal("allowed concurrent storage owner")
	}
	if err := ReleaseLock(first); err != nil {
		t.Fatal(err)
	}
	third, err := AcquireLock(dir)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	if err := ReleaseLock(third); err != nil {
		t.Fatal(err)
	}
}
