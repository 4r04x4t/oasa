package epg

import (
	"bufio"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Channel is an XMLTV channel, listed so the operator can pick its ID.
type Channel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type langText struct {
	Lang string `xml:"lang,attr"`
	Text string `xml:",chardata"`
}

type xmlProgramme struct {
	Titles     []langText `xml:"title"`
	SubTitles  []langText `xml:"sub-title"`
	Descs      []langText `xml:"desc"`
	Categories []langText `xml:"category"`
	URL        string     `xml:"url"`
}

// latin1Reader converts ISO-8859-1 bytes to UTF-8.
type latin1Reader struct {
	r   *bufio.Reader
	buf []byte
}

func (l *latin1Reader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		if len(l.buf) > 0 {
			c := copy(p[n:], l.buf)
			l.buf = l.buf[c:]
			n += c
			continue
		}
		b, err := l.r.ReadByte()
		if err != nil {
			if n > 0 {
				return n, nil
			}
			return 0, err
		}
		if b < 0x80 {
			p[n] = b
			n++
			continue
		}
		l.buf = utf8.AppendRune(l.buf[:0], rune(b))
	}
	return n, nil
}

func newXMLDecoder(r io.Reader) *xml.Decoder {
	d := xml.NewDecoder(r)
	d.Strict = true
	// No custom entities: an internal DTD entity is never expanded.
	d.Entity = nil
	d.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(strings.TrimSpace(charset)) {
		case "utf-8", "utf8", "us-ascii", "ascii":
			return input, nil
		case "iso-8859-1", "iso8859-1", "latin1", "latin-1":
			return &latin1Reader{r: bufio.NewReader(input)}, nil
		}
		return nil, fmt.Errorf("unsupported XML encoding %q", CleanText(charset, 40))
	}
	return d
}

func attr(se xml.StartElement, name string) string {
	for _, a := range se.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// pickLang returns the text in the preferred language (a prefix match, so
// "hu" matches "hu-HU"), else the first one.
func pickLang(list []langText, language string) string {
	if len(list) == 0 {
		return ""
	}
	if language != "" {
		for _, item := range list {
			if strings.EqualFold(item.Lang, language) || strings.HasPrefix(strings.ToLower(item.Lang), strings.ToLower(language)+"-") {
				return item.Text
			}
		}
	}
	return list[0].Text
}

var xmltvLayouts = []string{"20060102150405 Z0700", "20060102150405Z0700", "20060102150405 Z07", "200601021504 Z0700", "200601021504Z0700"}

// xmltvZones are zone names with one common meaning, in hours east of UTC.
// Any other name (such as EST, used on two continents) is read only when it
// belongs to the source's own zone.
var xmltvZones = map[string]int{"UTC": 0, "GMT": 0, "WET": 0, "WEST": 1, "BST": 1, "CET": 1, "CEST": 2, "EET": 2, "EEST": 3, "MSK": 3}

var xmltvLocalLayouts = []string{"20060102150405", "200601021504", "2006010215", "20060102"}

// parseXMLTVTime reads "20261210060000 +0100"; without an offset the time is
// in loc, falling back to shorter precisions. A zone name is looked up in loc
// and then in xmltvZones; ok is false for an unknown one, which time.Parse
// would silently read as UTC.
func parseXMLTVTime(value string, loc *time.Location) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 40 {
		return time.Time{}, false
	}
	for _, layout := range xmltvLayouts {
		if t, err := time.Parse(layout, value); err == nil {
			return t, true
		}
	}
	for _, layout := range []string{"20060102150405 MST", "200601021504 MST"} {
		t, err := time.ParseInLocation(layout, value, loc)
		if err != nil {
			continue
		}
		if t.Location() == loc {
			return t, true
		}
		name, _ := t.Zone()
		hours, ok := xmltvZones[name]
		return t.Add(-time.Duration(hours) * time.Hour), ok
	}
	for _, layout := range xmltvLocalLayouts {
		if t, err := time.ParseInLocation(layout, value, loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ParseXMLTV streams an XMLTV document and returns the programmes of
// channel (all channels when empty) that overlap w (a day of margin is kept
// so a missing stop can be filled from the next start). Titles, sub-titles,
// descriptions and categories prefer language. The caller decompresses
// gzip data. Custom entities are never expanded.
func ParseXMLTV(r io.Reader, channel, language string, loc *time.Location, w Window) ([]Programme, error) {
	if loc == nil {
		loc = time.UTC
	}
	d := newXMLDecoder(r)
	keep := w
	if !keep.zero() {
		keep = Window{From: w.From.Add(-24 * time.Hour), To: w.To.Add(24 * time.Hour)}
	}
	var list []Programme
	seen := 0
	for {
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid XMLTV data: %w", err)
		}
		se, ok := token.(xml.StartElement)
		if !ok || se.Name.Local != "programme" {
			continue
		}
		seen++
		if channel != "" && attr(se, "channel") != channel {
			if err := d.Skip(); err != nil {
				return nil, fmt.Errorf("invalid XMLTV data: %w", err)
			}
			continue
		}
		start, ok := parseXMLTVTime(attr(se, "start"), loc)
		stop, hasStop := parseXMLTVTime(attr(se, "stop"), loc)
		if !ok || !keep.overlaps(start, start.Add(MaxDuration)) || hasStop && !keep.overlaps(start, stop) {
			if err := d.Skip(); err != nil {
				return nil, fmt.Errorf("invalid XMLTV data: %w", err)
			}
			continue
		}
		var x xmlProgramme
		if err := d.DecodeElement(&x, &se); err != nil {
			return nil, fmt.Errorf("invalid XMLTV data: %w", err)
		}
		p := Programme{Title: pickLang(x.Titles, language), Subtitle: pickLang(x.SubTitles, language),
			Description: pickLang(x.Descs, language), Category: pickLang(x.Categories, language), URL: x.URL, Start: start,
			ExternalID: "s:" + strconv.FormatInt(start.Unix(), 10)}
		if hasStop {
			p.End = stop
		}
		list = append(list, p)
		if len(list) > 4*MaxProgrammes {
			return nil, errors.New("the XMLTV data has too many programmes for this channel")
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Start.Before(list[j].Start) })
	for i := range list {
		if list[i].End.IsZero() && i+1 < len(list) && list[i+1].Start.After(list[i].Start) {
			list[i].End, list[i].EndEstimated = list[i+1].Start, true
		}
	}
	out := list[:0]
	for _, p := range list {
		if !p.End.IsZero() && w.overlaps(p.Start, p.End) || p.End.IsZero() && w.overlaps(p.Start, p.Start.Add(time.Second)) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		if seen == 0 {
			return nil, errors.New("the XMLTV data has no programmes")
		}
		return nil, ErrNoProgrammes
	}
	return out, nil
}

// XMLTVChannels lists at most limit channels of an XMLTV document. Reading
// stops at the first programme, as XMLTV lists channels first.
func XMLTVChannels(r io.Reader, limit int) ([]Channel, error) {
	d := newXMLDecoder(r)
	var out []Channel
	for len(out) < limit {
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, fmt.Errorf("invalid XMLTV data: %w", err)
		}
		se, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == "programme" {
			break
		}
		if se.Name.Local != "channel" {
			continue
		}
		var c struct {
			Names []langText `xml:"display-name"`
		}
		if err := d.DecodeElement(&c, &se); err != nil {
			return out, fmt.Errorf("invalid XMLTV data: %w", err)
		}
		out = append(out, Channel{ID: CleanText(attr(se, "id"), 200), Name: CleanText(pickLang(c.Names, ""), 200)})
	}
	return out, nil
}
