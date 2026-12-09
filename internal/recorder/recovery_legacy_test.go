package recorder

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveryDoesNotGuessLegacyFileFinalization(t *testing.T) {
	dir := t.TempDir()
	stationDir := filepath.Join(dir, "station")
	if err := os.MkdirAll(stationDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stationDir, "station_20260101_120000.mp3")
	if err := os.WriteFile(path, []byte("unverified incomplete file"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE segments(id INTEGER PRIMARY KEY,filepath TEXT)"); err != nil {
		t.Fatal(err)
	}
	worker := Worker{DB: db, Root: dir}
	if err := worker.Recover(context.Background(), Station{ID: 1, Slug: "station"}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM segments").Scan(&count); err != nil || count != 0 {
		t.Fatalf("unverified legacy segment indexed: %d, %v", count, err)
	}
}
