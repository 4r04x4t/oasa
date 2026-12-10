package usage

import (
	"testing"
	"time"
)

func lookup(m map[string]string) func(string) string {
	return func(key string) string { return m[key] }
}

func TestPeriodsRollOverOnTheResetDay(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		now   string
		day   int
		key   string
		reset string
	}{
		{"2026-12-31T23:59:59Z", 1, "2026-12-01", "2027-01-01T00:00:00Z"},
		{"2027-01-01T00:00:00Z", 1, "2027-01-01", "2027-02-01T00:00:00Z"},
		{"2026-12-14T23:59:59Z", 15, "2026-11-15", "2026-12-15T00:00:00Z"},
		{"2026-12-15T00:00:00Z", 15, "2026-12-15", "2027-01-15T00:00:00Z"},
		{"2027-01-10T12:00:00Z", 28, "2026-12-28", "2027-01-28T00:00:00Z"},
		{"2027-03-01T08:00:00+02:00", 1, "2027-03-01", "2027-04-01T00:00:00Z"},
		{"2027-03-01T01:00:00+02:00", 1, "2027-02-01", "2027-03-01T00:00:00Z"},
	} {
		now := at(c.now)
		if got := PeriodKey(now, c.day); got != c.key {
			t.Errorf("%s day %d: key %s, want %s", c.now, c.day, got, c.key)
		}
		if got := NextReset(now, c.day); !got.Equal(at(c.reset)) {
			t.Errorf("%s day %d: reset %s, want %s", c.now, c.day, got, c.reset)
		}
	}
	if MonthKey(at("2026-12-31T23:59:59Z")) != "2026-12" || MonthKey(at("2027-01-01T00:00:00Z")) != "2027-01" {
		t.Fatal("calendar month keys")
	}
	if !NextMonth(at("2026-12-31T23:59:59Z")).Equal(at("2027-01-01T00:00:00Z")) {
		t.Fatal("next month")
	}
	if DaysUntil(at("2026-12-31T12:00:00Z"), at("2027-01-01T00:00:00Z")) != 1 || DaysUntil(at("2027-01-01T00:00:00Z"), at("2027-01-01T00:00:00Z")) != 0 {
		t.Fatal("days until reset")
	}
}

func TestParseCapsAndPreset(t *testing.T) {
	c, err := Parse(lookup(nil))
	if err != nil || c.StorageCap != 0 || c.StorageAction != ActionStop || c.ResetDay != 1 || c.Enforce != EnforceWarn ||
		c.Destinations["s3"].Any() || c.Destinations["ftp"].Any() {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = Parse(lookup(map[string]string{"OASA_STORAGE_CAP": "50GiB", "OASA_STORAGE_CAP_ACTION": "delete-oldest",
		"OASA_DATA_CAP_IN": "1TB", "OASA_DATA_CAP_OUT": "500GB", "OASA_DATA_CAP_RESET_DAY": "15", "OASA_DATA_CAP_ENFORCE": "stop",
		"OASA_S3_CAP_PRESET": "r2-free", "OASA_S3_MAX_CLASS_A_PER_MONTH": "500000", "OASA_FTP_MAX_STORED_BYTES": "2GB"}))
	if err != nil {
		t.Fatal(err)
	}
	s3 := c.Destinations["s3"]
	if c.StorageCap != 50<<30 || c.StorageAction != ActionDeleteOldest || c.DataCapIn != 1e12 || c.DataCapOut != 5e11 ||
		c.ResetDay != 15 || c.Enforce != EnforceStop || s3.MaxStoredBytes != 9e9 || s3.MaxClassA != 500000 || s3.MaxClassB != 9e6 ||
		c.Destinations["ftp"].MaxStoredBytes != 2e9 {
		t.Fatalf("parsed: %+v %+v", c, s3)
	}
	for _, bad := range []map[string]string{
		{"OASA_STORAGE_CAP": "lots"}, {"OASA_STORAGE_CAP": "10KB"}, {"OASA_STORAGE_CAP_ACTION": "panic"},
		{"OASA_DATA_CAP_RESET_DAY": "29"}, {"OASA_DATA_CAP_RESET_DAY": "0"}, {"OASA_DATA_CAP_ENFORCE": "kill"},
		{"OASA_S3_CAP_PRESET": "r2-paid"}, {"OASA_S3_MAX_CLASS_B_PER_MONTH": "-1"},
		{"OASA_S3_CAP_PRESET": "r2-free", "OASA_S3_STORAGE_CLASS": "STANDARD_IA"},
	} {
		if _, err := Parse(lookup(bad)); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	if _, err := Parse(lookup(map[string]string{"OASA_S3_CAP_PRESET": "r2-free", "OASA_S3_STORAGE_CLASS": "standard"})); err != nil {
		t.Fatalf("standard class refused: %v", err)
	}
	if SuggestPreset("https://abc123.r2.cloudflarestorage.com") != PresetR2Free || SuggestPreset("https://abc.R2.cloudflarestorage.com:443/x") != PresetR2Free ||
		SuggestPreset("https://s3.eu-central-1.amazonaws.com") != "" {
		t.Fatal("preset suggestion")
	}
}

func TestLevels(t *testing.T) {
	for _, c := range []struct {
		used, limit int64
		want        int
	}{{0, 0, 0}, {10, 0, 0}, {79, 100, 0}, {80, 100, 80}, {94, 100, 80}, {95, 100, 95}, {99, 100, 95}, {100, 100, 100}, {150, 100, 100}} {
		if got := Level(c.used, c.limit); got != c.want {
			t.Errorf("Level(%d,%d) = %d, want %d", c.used, c.limit, got, c.want)
		}
	}
	if Percent(1, 3) != 33.3 || Percent(5, 0) != 0 {
		t.Fatal("percent")
	}
}
