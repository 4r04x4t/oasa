package trackstats

import (
	"sort"
	"unicode/utf8"
)

// NFC is done with the tables in nfc_tables.go, generated from
// golang.org/x/text/unicode/norm. The module stays free of that dependency,
// whose current versions need a newer Go than go.mod states. Only the Basic
// Multilingual Plane is covered (plus Hangul, which is algorithmic); other
// characters are kept as they are, which is NFC for nearly all text.

var (
	composeMap   map[[2]rune]rune
	decomposeMap map[rune][2]rune
)

func init() {
	composeMap = make(map[[2]rune]rune, len(compositions))
	decomposeMap = make(map[rune][2]rune, len(compositions))
	for _, c := range compositions {
		composeMap[[2]rune{c[0], c[1]}] = c[2]
		decomposeMap[c[2]] = [2]rune{c[0], c[1]}
	}
}

const (
	hangulBase  = 0xAC00
	hangulL     = 0x1100
	hangulV     = 0x1161
	hangulT     = 0x11A7
	hangulLN    = 19
	hangulVN    = 21
	hangulTN    = 28
	hangulNN    = hangulVN * hangulTN
	hangulCount = hangulLN * hangulNN
)

// combiningClass returns the canonical combining class of r (0 for
// starters).
func combiningClass(r rune) int {
	if r < 0x0300 {
		return 0
	}
	i := sort.Search(len(combiningClasses), func(i int) bool { return combiningClasses[i][1] >= r })
	if i < len(combiningClasses) && combiningClasses[i][0] <= r {
		return int(combiningClasses[i][2])
	}
	return 0
}

// decompose appends the full canonical decomposition of r.
func decompose(out []rune, r rune) []rune {
	if r < 0xC0 {
		return append(out, r)
	}
	if s := r - hangulBase; s >= 0 && s < hangulCount {
		out = append(out, hangulL+s/hangulNN, hangulV+(s%hangulNN)/hangulTN)
		if t := s % hangulTN; t != 0 {
			out = append(out, hangulT+t)
		}
		return out
	}
	if value, ok := singletons[r]; ok {
		for _, c := range value {
			out = decompose(out, c)
		}
		return out
	}
	if pair, ok := decomposeMap[r]; ok {
		out = decompose(out, pair[0])
		return append(out, pair[1])
	}
	return append(out, r)
}

// compose returns the primary composite of a and b, if any.
func compose(a, b rune) (rune, bool) {
	if a >= hangulL && a < hangulL+hangulLN && b >= hangulV && b < hangulV+hangulVN {
		return hangulBase + ((a-hangulL)*hangulVN+(b-hangulV))*hangulTN, true
	}
	if s := a - hangulBase; s >= 0 && s < hangulCount && s%hangulTN == 0 && b > hangulT && b < hangulT+hangulTN {
		return a + (b - hangulT), true
	}
	c, ok := composeMap[[2]rune{a, b}]
	return c, ok
}

// nfc returns s in Unicode Normalization Form C. Invalid UTF-8 is replaced
// by U+FFFD.
func nfc(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return s
	}
	decomposed := make([]rune, 0, len(s))
	for _, r := range s {
		decomposed = decompose(decomposed, r)
	}
	// Canonical ordering: a stable sort of each run of combining marks.
	for i := 0; i < len(decomposed); {
		if combiningClass(decomposed[i]) == 0 {
			i++
			continue
		}
		j := i
		for j < len(decomposed) && combiningClass(decomposed[j]) != 0 {
			j++
		}
		run := decomposed[i:j]
		sort.SliceStable(run, func(a, b int) bool { return combiningClass(run[a]) < combiningClass(run[b]) })
		i = j
	}
	// Canonical composition.
	out := make([]rune, 0, len(decomposed))
	starter := -1
	last := -1 // class of the last character after the starter; -1: none
	for _, r := range decomposed {
		class := combiningClass(r)
		if starter >= 0 && (last == -1 || (last != 0 && last < class)) {
			if c, ok := compose(out[starter], r); ok {
				out[starter] = c
				continue
			}
		}
		if class == 0 {
			starter = len(out)
			last = -1
		} else {
			last = class
		}
		out = append(out, r)
	}
	return string(out)
}
