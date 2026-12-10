package settings

import "testing"

// Threads and rate limits stay the last groups of the settings page; the
// observer's settings come before them.
func TestLimitGroupsComeLast(t *testing.T) {
	last := Definitions[len(Definitions)-len(limitDefinitions):]
	for i, d := range last {
		if d.Key != limitDefinitions[i].Key {
			t.Fatalf("definition %d is %s, want %s", len(Definitions)-len(limitDefinitions)+i, d.Key, limitDefinitions[i].Key)
		}
	}
	seen := map[string]bool{}
	for _, d := range Definitions {
		if seen[d.Key] {
			t.Errorf("%s is defined twice", d.Key)
		}
		seen[d.Key] = true
	}
	if !seen["OASA_OBSERVER"] || !seen["OASA_SERVERS"] {
		t.Fatal("observer settings missing")
	}
}
