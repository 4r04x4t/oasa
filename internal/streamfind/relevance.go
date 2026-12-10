package streamfind

import (
	"net"
	"net/url"
	"strings"
)

// siteHint is what is known about the station's own web site: its domain,
// the country of its country-code domain and the page language.
type siteHint struct {
	site     string
	country  string
	language string
}

// genericDomains are two-letter top-level domains used worldwide, so they
// say nothing about a station's country.
var genericDomains = map[string]bool{"fm": true, "am": true, "tv": true, "io": true, "me": true, "co": true, "cc": true,
	"ws": true, "to": true, "ai": true, "gg": true, "la": true, "nu": true, "eu": true, "uk": false}

// hintFromURL derives a site hint from an address; lang is the page's
// language attribute, if known.
func hintFromURL(u *url.URL, lang string) siteHint {
	if u == nil {
		return siteHint{}
	}
	host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
	hint := siteHint{site: siteOf(host), language: strings.ToLower(lang)}
	if dot := strings.LastIndexByte(host, '.'); dot >= 0 {
		tld := host[dot+1:]
		if len(tld) == 2 && !genericDomains[tld] {
			hint.country = strings.ToUpper(tld)
			if hint.country == "UK" {
				hint.country = "GB"
			}
		}
	}
	return hint
}

// looksLikeDomain reports a query such as "kissfm.ua", "www.kissfm.ua" or
// a URL. A bare word with a dot and capitals ("Hit.FM", "Radio.Record",
// "1.FM") is a station name, and so is a domain whose name label is too
// short or only digits to search for.
func looksLikeDomain(query string) (*url.URL, bool) {
	query = strings.TrimSpace(query)
	if strings.ContainsAny(query, " \t") || !strings.Contains(query, ".") {
		return nil, false
	}
	lower := strings.ToLower(query)
	explicit := strings.Contains(query, "://") || strings.HasPrefix(lower, "www.") || strings.Contains(query, "/")
	if !explicit && query != lower {
		return nil, false
	}
	raw := query
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := checkURL(raw)
	if err != nil || !webAddress.MatchString(strings.TrimPrefix(strings.TrimPrefix(query, "https://"), "http://")) {
		return nil, false
	}
	labels := strings.Split(u.Hostname(), ".")
	if len(labels[len(labels)-1]) < 2 && net.ParseIP(u.Hostname()) == nil {
		return nil, false
	}
	if label := nameFromDomain(u); !explicit && (len(label) < 3 || strings.Trim(label, "0123456789") == "") {
		return nil, false
	}
	return u, true
}

// nameFromDomain turns "www.kissfm.ua" into "kissfm", the most specific
// label of the domain.
func nameFromDomain(u *url.URL) string {
	site := siteOf(strings.TrimPrefix(u.Hostname(), "www."))
	label, _, _ := strings.Cut(site, ".")
	return label
}

// relevance rates how well a directory hit matches the query and the site
// hint. The directories match names loosely, so a search for "Park FM"
// also returns "Linkin Park" and Park FMs of other countries.
func relevance(query string, hint siteHint, c Candidate) int {
	wanted := tokens(query)
	have := tokens(c.Name)
	inName := map[string]bool{}
	for _, word := range have {
		inName[word] = true
	}
	matched := 0
	for _, word := range wanted {
		if inName[word] {
			matched++
		}
	}
	points := 0
	if len(wanted) > 0 {
		points = 60 * matched / len(wanted)
	}
	if key := strings.Join(wanted, ""); key != "" {
		name := strings.Join(have, "")
		switch {
		case name == key:
			points += 25
		case strings.HasPrefix(name, key):
			points += 12
		case strings.Contains(name, key):
			points += 6
		}
	}
	// Words in the name that were not asked for make a different station
	// more likely ("Radio Park FM Poland", "Linkin Park").
	extra := len(have) - matched
	points -= min(extra*4, 20)
	if hint.site != "" {
		if c.Homepage != "" && siteOf(strings.TrimPrefix(hostOf(c.Homepage), "www.")) == hint.site {
			points += 60
		}
		if siteOf(hostOf(c.URL)) == hint.site {
			points += 40
		}
	}
	if hint.country != "" && c.countryCode != "" {
		if strings.EqualFold(hint.country, c.countryCode) {
			points += 20
		} else {
			points -= 10
		}
	}
	if hint.language != "" && c.language != "" && strings.Contains(strings.ToLower(c.language), languageNames[hint.language]) && languageNames[hint.language] != "" {
		points += 8
	}
	return points
}

// languageNames maps page language codes to radio-browser's language names.
var languageNames = map[string]string{"hu": "hungarian", "sk": "slovak", "cs": "czech", "pl": "polish", "de": "german",
	"en": "english", "fr": "french", "es": "spanish", "it": "italian", "pt": "portuguese", "nl": "dutch", "ro": "romanian",
	"ru": "russian", "uk": "ukrainian", "sr": "serbian", "hr": "croatian", "sl": "slovenian", "bg": "bulgarian", "el": "greek",
	"tr": "turkish", "sv": "swedish", "da": "danish", "no": "norwegian", "fi": "finnish", "lt": "lithuanian", "lv": "latvian",
	"et": "estonian", "be": "belarusian", "ja": "japanese", "zh": "chinese", "ko": "korean", "ar": "arabic", "he": "hebrew"}
