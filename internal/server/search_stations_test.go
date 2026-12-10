package server

import (
	"regexp"
	"strings"
	"testing"
)

// The search section's station list is filled from the cached station list.
// Its own poll runs alongside loadStations(), so after a page load (a
// language switch reloads the page) the list was empty until the next poll:
// loadStations() must refill it right after it stores the stations.
func TestSearchStationsFollowTheStationList(t *testing.T) {
	app, err := webFiles.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	body := regexp.MustCompile(`(?s)async function loadStations\(\) \{.*?\n\}`).FindString(string(app))
	stored := strings.Index(body, "stationList = data.stations;")
	refilled := strings.Index(body, `if (typeof fillSearchStations === "function") fillSearchStations();`)
	if stored < 0 || refilled < stored {
		t.Fatalf("loadStations does not refill the search stations after storing them:\n%s", body)
	}
	search, err := webFiles.ReadFile("web/transcription.js")
	if err != nil {
		t.Fatal(err)
	}
	fill := regexp.MustCompile(`(?s)function fillSearchStations\(\) \{.*?\n\}`).FindString(string(search))
	if !strings.Contains(fill, `t("All stations")`) || !strings.Contains(fill, "stationList.map(") {
		t.Fatalf("fillSearchStations must list the cached stations after \"All stations\":\n%s", fill)
	}
}
