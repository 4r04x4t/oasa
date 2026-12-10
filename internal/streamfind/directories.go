package streamfind

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const directoryHits = 30

// searchRadioBrowser uses the public radio-browser.info API, which is meant
// for applications and asks for a descriptive User-Agent.
func (f *Finder) searchRadioBrowser(ctx context.Context, query string) ([]Candidate, error) {
	params := url.Values{"name": {query}, "limit": {strconv.Itoa(directoryHits)}, "hidebroken": {"true"}, "order": {"votes"}, "reverse": {"true"}}
	// Directory APIs always get the finder's own descriptive User-Agent,
	// never a station's custom one: these requests do not go to the station,
	// and radio-browser asks applications to identify themselves.
	resp, err := f.Fetcher.get(ctx, strings.TrimRight(f.RadioBrowserURL, "/")+"/json/stations/search?"+params.Encode(), "",
		1<<20, 15*time.Second, "application/json")
	if err != nil {
		return nil, err
	}
	if resp.Truncated {
		return nil, errors.New("directory response too large")
	}
	var stations []struct {
		Name        string `json:"name"`
		URL         string `json:"url"`
		URLResolved string `json:"url_resolved"`
		Homepage    string `json:"homepage"`
		Country     string `json:"country"`
		CountryCode string `json:"countrycode"`
		Language    string `json:"language"`
		Codec       string `json:"codec"`
		Bitrate     int64  `json:"bitrate"`
	}
	if err := json.Unmarshal(resp.Body, &stations); err != nil {
		return nil, errors.New("invalid directory response")
	}
	var out []Candidate
	for _, station := range stations {
		raw := station.URLResolved
		if raw == "" {
			raw = station.URL
		}
		u, err := checkURL(raw)
		if err != nil {
			continue
		}
		c := Candidate{URL: u.String(), Found: "radio-browser.info", Name: cleanText(station.Name, 200),
			Country: cleanText(station.Country, 80), DirectoryCodec: cleanText(station.Codec, 40),
			countryCode: cleanText(station.CountryCode, 2), language: cleanText(station.Language, 100)}
		if station.Bitrate > 0 && station.Bitrate < 10000 {
			c.DirectoryBitRate = station.Bitrate * 1000
		}
		if home, err := checkURL(station.Homepage); err == nil {
			c.Homepage = home.String()
		}
		out = append(out, c)
		if len(out) >= directoryHits {
			break
		}
	}
	return out, nil
}

var (
	rcastCard = regexp.MustCompile(`(?s)<div class="dir-card js-station"(.*?)class="dir-title-link"[^>]*>(.*?)</a>`)
	rcastAttr = regexp.MustCompile(`data-(stream-url|view-url)="([^"]+)"`)
	stripTags = regexp.MustCompile(`<[^>]*>`)
)

// searchRcast reads the rcast.net directory search page, which lists the
// stream address of every station card in the HTML.
func (f *Finder) searchRcast(ctx context.Context, query string) ([]Candidate, error) {
	base, err := checkURL(f.RcastURL)
	if err != nil {
		return nil, err
	}
	params := url.Values{"q": {query}, "p": {"1"}, "v": {"grid"}}
	// As for radio-browser, the station's User-Agent is never sent here.
	resp, err := f.Fetcher.get(ctx, strings.TrimRight(base.String(), "/")+"/dir?"+params.Encode(), "", 2<<20, 15*time.Second, "text/html")
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, card := range rcastCard.FindAllStringSubmatch(string(resp.Body), -1) {
		var stream, view string
		for _, attr := range rcastAttr.FindAllStringSubmatch(card[1], -1) {
			if attr[1] == "stream-url" {
				stream = html.UnescapeString(attr[2])
			} else {
				view = html.UnescapeString(attr[2])
			}
		}
		u, err := checkURL(stream)
		if err != nil {
			continue
		}
		c := Candidate{URL: u.String(), Found: "rcast.net", Name: cleanText(html.UnescapeString(stripTags.ReplaceAllString(card[2], "")), 200)}
		if page, ok := resolve(resp.URL, view); ok && view != "" {
			c.Homepage = page.String()
		}
		out = append(out, c)
		if len(out) >= directoryHits {
			break
		}
	}
	return out, nil
}
