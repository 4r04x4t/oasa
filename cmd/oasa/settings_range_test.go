package main

import (
	"math/big"
	"strings"
	"testing"
	"time"

	settingdefs "onlineaudiostreamarchiver/internal/settings"
)

// startupAccepts runs the startup parser with key set to value.
func startupAccepts(t *testing.T, key, value string) error {
	t.Helper()
	get := settingdefs.Lookup(map[string]string{key: value}, func(string) string { return "" })
	_, err := settingsFrom(func(k string) string {
		if k == "OASA_STORAGE" {
			return "/data"
		}
		return get(k)
	})
	return err
}

// The ranges in the definitions, which the page shows and checks, are those
// of the startup parser: it accepts Min and Max and refuses one step outside,
// and so does Check.
func TestDefinitionRangesAreThoseOfStartup(t *testing.T) {
	tested := 0
	for _, d := range settingdefs.Definitions {
		if d.Min == "" {
			continue
		}
		tested++
		var below, above string
		switch d.Kind {
		case settingdefs.Number:
			step := "1"
			if d.Step == "any" {
				step = "0.001"
			}
			below, above = addNumber(t, d.Min, "-"+step), addNumber(t, d.Max, step)
		case settingdefs.Duration:
			low, _ := time.ParseDuration(d.Min)
			high, _ := time.ParseDuration(d.Max)
			below, above = (low - time.Second).String(), (high + time.Second).String()
		case settingdefs.Size:
			low, _ := settingdefs.ParseBytes(d.Min)
			below = addNumber(t, big.NewFloat(low).Text('f', 0), "-1")
			above = "1048577TiB"
		}
		for _, value := range []string{d.Min, d.Max} {
			if err := startupAccepts(t, d.Key, value); err != nil {
				t.Errorf("startup refuses the limit %s=%s: %v", d.Key, value, err)
			}
			if err := settingdefs.Check(d, value); err != nil {
				t.Errorf("Check refuses the limit %s=%s: %v", d.Key, value, err)
			}
		}
		wrong := []string{below, above, "NaN", "Inf", "-Inf"}
		if d.Kind == settingdefs.Number && d.Step == "" {
			wrong = append(wrong, d.Min+".5")
		}
		for _, value := range wrong {
			if startupAccepts(t, d.Key, value) == nil {
				t.Errorf("startup accepts %s=%s", d.Key, value)
			}
			if settingdefs.Check(d, value) == nil {
				t.Errorf("Check accepts %s=%s", d.Key, value)
			}
		}
		if d.Step == "any" {
			if value := addNumber(t, d.Max, "-0.5"); startupAccepts(t, d.Key, value) != nil || settingdefs.Check(d, value) != nil {
				t.Errorf("%s=%s is refused", d.Key, value)
			}
		}
	}
	if tested < 50 {
		t.Fatalf("only %d settings have a range", tested)
	}
}

func addNumber(t *testing.T, a, b string) string {
	t.Helper()
	x, ok := new(big.Rat).SetString(a)
	y, ok2 := new(big.Rat).SetString(b)
	if !ok || !ok2 {
		t.Fatalf("not numbers: %q %q", a, b)
	}
	return strings.TrimSuffix(strings.TrimRight(x.Add(x, y).FloatString(3), "0"), ".")
}

// What the page offers must be possible: every choice, and every example
// that does not need other settings.
func TestStartupAcceptsTheChoicesAndExamples(t *testing.T) {
	needsOthers := func(err error) bool {
		text := err.Error()
		return strings.Contains(text, "configured together") || strings.Contains(text, "requires a bot token") || strings.Contains(text, "OASA_LLM_LOCAL_MODEL must be set") ||
			strings.HasPrefix(text, "backups need OASA_BACKUP_KEY")
	}
	for _, d := range settingdefs.Definitions {
		if d.Bootstrap {
			continue
		}
		values := []string{d.Example}
		if d.Kind == settingdefs.Order {
			values = append(values, strings.Join(d.Choices, ","))
		}
		if d.Kind == settingdefs.Choice || d.Kind == settingdefs.Order {
			values = append(values, d.Choices...)
		}
		for _, value := range values {
			if err := startupAccepts(t, d.Key, value); err != nil && !needsOthers(err) {
				t.Errorf("%s=%s: %v", d.Key, value, err)
			}
		}
	}
}
