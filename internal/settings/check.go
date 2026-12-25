package settings

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxSize is the largest Size that startup accepts, 1<<60 bytes.
const maxSize = "1048576TiB"

// refusals are the messages of startup for lists that have their own.
var refusals = map[string]string{
	"OASA_STREAM_DIRECTORIES":   "OASA_STREAM_DIRECTORIES accepts radio-browser, rcast, onlinestream or none",
	"OASA_TRANSCRIBE_ENGINES":   "OASA_TRANSCRIBE_ENGINES must list whisper-local, workers-ai or openai-api, separated by commas",
	"OASA_LLM_PROVIDERS":        "OASA_LLM_PROVIDERS must list workers-ai, local or anthropic, separated by commas",
	"OASA_TELEGRAM_USERS":       "OASA_TELEGRAM_USERS must list at least one numeric user ID",
	"OASA_TELEGRAM_CHATS":       "OASA_TELEGRAM_CHATS must list at least one numeric chat ID",
	"OASA_TELEGRAM_ADMINS":      "OASA_TELEGRAM_ADMINS must be numeric user IDs",
	"OASA_TELEGRAM_ALERT_CHATS": "OASA_TELEGRAM_ALERT_CHATS must be numeric chat IDs",
	"OASA_TRUSTED_PROXIES":      "OASA_TRUSTED_PROXIES must list at most 16 IP addresses or CIDR ranges, none of them /0",
}

// Check tells why value cannot be a value of d, looking at nothing but its
// form and range. Empty is always accepted: it means the default. Startup
// also checks how the settings fit together and what is on this machine.
func Check(d Definition, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	switch d.Kind {
	case Bool:
		if text := BoolText(value); text != "true" && text != "false" {
			return fmt.Errorf("%s must be true or false", d.Key)
		}
	case Number:
		return checkNumber(d, value)
	case Duration:
		return checkDuration(d, value)
	case Size:
		return checkSize(d, value)
	case Choice:
		if !slices.Contains(d.Choices, strings.ToLower(value)) {
			return notAChoice(d)
		}
	case Order, List:
		if d.Choices != nil {
			if _, ok := selection(d, value); !ok {
				return notAChoice(d)
			}
			return nil
		}
		if d.Key == "OASA_TRUSTED_PROXIES" {
			_, err := ParseTrustedProxies(value)
			return err
		}
		return checkIDs(d, value)
	}
	return nil
}

func notAChoice(d Definition) error {
	if text := refusals[d.Key]; text != "" {
		return errors.New(text)
	}
	return fmt.Errorf("%s must be one of: %s", d.Key, strings.Join(slices.DeleteFunc(slices.Clone(d.Choices), func(c string) bool { return c == "" }), ", "))
}

func checkNumber(d Definition, value string) error {
	low, high := bound(d.Min, -math.MaxFloat64), bound(d.Max, math.MaxFloat64)
	_, err := ParseNumber(value, low, high)
	kind := "number"
	if d.Step == "" {
		kind = "whole number"
		if err == nil {
			_, err = strconv.ParseInt(value, 10, 64)
		}
	}
	if err != nil {
		return fmt.Errorf("%s must be a %s from %s to %s", d.Key, kind, d.Min, d.Max)
	}
	return nil
}

func bound(text string, missing float64) float64 {
	if number, err := strconv.ParseFloat(text, 64); err == nil {
		return number
	}
	return missing
}

func checkDuration(d Definition, value string) error {
	parsed, err := time.ParseDuration(value)
	low, lowErr := time.ParseDuration(d.Min)
	high, highErr := time.ParseDuration(d.Max)
	if err != nil || lowErr == nil && parsed < low || highErr == nil && parsed > high {
		example := d.Default
		if example == "" {
			example = d.Example
		}
		return fmt.Errorf("%s must be a duration between %s and %s, e.g. %s", d.Key, d.Min, d.Max, example)
	}
	return nil
}

// checkSize accepts 0 below Min where empty means no cap, as startup does.
func checkSize(d Definition, value string) error {
	bytes, err := ParseBytes(value)
	low, _ := ParseBytes(d.Min)
	high, highErr := ParseBytes(d.Max)
	optional := d.Default == ""
	switch {
	case optional && (err != nil || bytes < 0 || highErr == nil && bytes > high):
		return fmt.Errorf("%s must be a size such as 9GB, or empty", d.Key)
	case optional && int64(bytes) != 0 && bytes < low:
		return fmt.Errorf("%s must be at least %s", d.Key, d.Min)
	case !optional && (err != nil || bytes < low || highErr == nil && bytes > high):
		return fmt.Errorf("%s must be a size of at least %s, e.g. %s", d.Key, d.Min, d.Default)
	}
	return nil
}

// checkIDs checks the lists of Telegram IDs. User IDs are positive, chat IDs
// may be negative. Other lists have no common form.
func checkIDs(d Definition, value string) error {
	text := refusals[d.Key]
	if text == "" {
		return nil
	}
	for _, field := range strings.Split(value, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
		if err != nil || id == 0 || id < 0 && strings.Contains(text, "user ID") {
			return errors.New(text)
		}
	}
	return nil
}

// maxTrustedProxies bounds OASA_TRUSTED_PROXIES.
const maxTrustedProxies = 16

// ParseTrustedProxies reads OASA_TRUSTED_PROXIES. A range of all addresses is
// refused: it would believe the address that any visitor claims to have.
func ParseTrustedProxies(value string) ([]netip.Prefix, error) {
	refused := errors.New(refusals["OASA_TRUSTED_PROXIES"])
	trusted, err := ParsePrefixes(value)
	if err != nil || len(trusted) > maxTrustedProxies {
		return nil, refused
	}
	for _, prefix := range trusted {
		if prefix.Bits() == 0 {
			return nil, refused
		}
	}
	return trusted, nil
}

// ParsePrefixes reads a comma-separated list of IP addresses and CIDR ranges.
func ParsePrefixes(value string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(part)
		if addr, addrErr := netip.ParseAddr(part); addrErr == nil {
			prefix, err = addr.Prefix(addr.BitLen())
		}
		if err != nil {
			return nil, fmt.Errorf("%q is not an IP address or CIDR range", part)
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

// Selected returns the choices that value, or the default when it is empty,
// selects of the Order or List d.
func Selected(d Definition, value string) ([]string, error) {
	if value = strings.TrimSpace(value); value == "" {
		value = d.Default
	}
	if value == "" {
		return nil, nil
	}
	text, ok := selection(d, value)
	if !ok {
		return nil, notAChoice(d)
	}
	return strings.Split(text, ","), nil
}

// selection reads the comma-separated Choices of an Order or List, each at
// most once; those of a List come back in the order of Choices, because
// theirs does not matter. The search in directories can be turned off with
// "none".
func selection(d Definition, value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "none" && d.Key == "OASA_STREAM_DIRECTORIES" {
		return value, true
	}
	var chosen []string
	for _, field := range strings.Split(value, ",") {
		field = strings.TrimSpace(field)
		if !slices.Contains(d.Choices, field) || slices.Contains(chosen, field) {
			return "", false
		}
		chosen = append(chosen, field)
	}
	if d.Kind == List {
		slices.SortFunc(chosen, func(a, b string) int { return slices.Index(d.Choices, a) - slices.Index(d.Choices, b) })
	}
	return strings.Join(chosen, ","), true
}

// ParseNumber reads a decimal number from low to high. It refuses NaN, which
// strconv.ParseFloat accepts and which is neither below nor above a limit.
func ParseNumber(value string, low, high float64) (float64, error) {
	number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || !(number >= low && number <= high) {
		return 0, errors.New("invalid number")
	}
	return number, nil
}

// ParseBytes reads a size such as "20GiB", "500MB" or "1073741824".
func ParseBytes(value string) (float64, error) {
	units := []struct {
		suffix string
		scale  float64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1}}
	value = strings.TrimSpace(value)
	scale := 1.0
	for _, unit := range units {
		if number, ok := strings.CutSuffix(value, unit.suffix); ok {
			value, scale = strings.TrimSpace(number), unit.scale
			break
		}
	}
	amount, err := strconv.ParseFloat(value, 64)
	bytes := amount * scale
	if err != nil || math.IsNaN(bytes) || math.IsInf(bytes, 0) {
		return 0, errors.New("invalid size")
	}
	return bytes, nil
}

// Shown is value as the interface shows it: the spelling of the definition
// for the values it can only choose from, and the default, which the program
// uses, for an empty one. Other values are returned unchanged.
func (d Definition) Shown(value string) string {
	switch {
	case d.Kind == Bool:
		value = BoolText(value)
	case d.Kind == Choice:
		if text := strings.ToLower(strings.TrimSpace(value)); slices.Contains(d.Choices, text) {
			value = text
		}
	case d.Choices != nil:
		if text, ok := selection(d, value); ok {
			value = text
		}
	default:
		return value
	}
	if strings.TrimSpace(value) == "" {
		return d.Default
	}
	return value
}

// Same reports whether the program does the same with both values.
func (d Definition) Same(a, b string) bool {
	if d.Kind == Secret {
		return a == b
	}
	used := func(value string) string {
		if value = strings.TrimSpace(d.Shown(value)); value == "" {
			return d.Default
		}
		return value
	}
	return used(a) == used(b)
}
