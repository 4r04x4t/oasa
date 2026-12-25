package internetarchive

import (
	"fmt"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/settings"
)

// Metadata that the settings accept but the client refuses would stop every
// upload. OASA adds the station name and up to 12 fields of its own.
func TestMetadataOfTheSettingsIsAccepted(t *testing.T) {
	var subjects []string
	for i := range 9 {
		subjects = append(subjects, strings.Repeat(fmt.Sprint(i), 200))
	}
	m := Metadata{Title: "x"}
	var err error
	if m.Subjects, err = settings.ParseArchiveSubjects(strings.Join(subjects, ",")); err != nil {
		t.Fatal(err)
	}
	m.Subjects = append(m.Subjects, "Station")
	name, value := strings.Repeat("a", 61), strings.Repeat("b", 1024)
	if m.Extra, err = settings.ParseArchiveExtraMetadata(fmt.Sprintf("%[1]s-a1=%[2]s,%[1]s-b=%[2]s,%[1]s-c=%[2]s,%[1]s-d=%[2]s", strings.TrimSuffix(name, "a"), value)); err != nil {
		t.Fatal(err)
	}
	for _, own := range []string{"coverage", "station-location", "station-country", "station-latitude", "station-longitude", "oasa-coverage", "oasa-audio-md5",
		"oasa-source", "oasa-station", "oasa-start", "oasa-end", "oasa-overlaps"} {
		m.Extra[own] = "x"
	}
	if err := validMetadata(m); err != nil || len(m.Extra) != 16 {
		t.Errorf("%d fields: %v", len(m.Extra), err)
	}
	for name := range reservedNames {
		if _, err := settings.ParseArchiveExtraMetadata(name + "=x"); err == nil {
			t.Errorf("the reserved name %s is accepted", name)
		}
	}
}
