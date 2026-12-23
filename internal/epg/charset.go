package epg

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// pageCharsets holds the last 128 or 96 characters of the supported
// single-byte charsets; the bytes before them are the same in Unicode.
var pageCharsets = map[string]string{
	"windows-1250": "€\u0081‚\u0083„…†‡\u0088‰Š‹ŚŤŽŹ\u0090‘’“”•–—\u0098™š›śťžź\u00a0ˇ˘Ł¤Ą¦§¨©Ş«¬\u00ad®Ż°±˛ł´µ¶·¸ąş»Ľ˝ľżŔÁÂĂÄĹĆÇČÉĘËĚÍÎĎĐŃŇÓÔŐÖ×ŘŮÚŰÜÝŢßŕáâăäĺćçčéęëěíîďđńňóôőö÷řůúűüýţ˙",
	"windows-1251": "ЂЃ‚ѓ„…†‡€‰Љ‹ЊЌЋЏђ‘’“”•–—\u0098™љ›њќћџ\u00a0ЎўЈ¤Ґ¦§Ё©Є«¬\u00ad®Ї°±Ііґµ¶·ё№є»јЅѕїАБВГДЕЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯабвгдежзийклмнопрстуфхцчшщъыьэюя",
	"windows-1252": "€\u0081‚ƒ„…†‡ˆ‰Š‹Œ\u008dŽ\u008f\u0090‘’“”•–—˜™š›œ\u009džŸ\u00a0¡¢£¤¥¦§¨©ª«¬\u00ad®¯°±²³´µ¶·¸¹º»¼½¾¿ÀÁÂÃÄÅÆÇÈÉÊËÌÍÎÏÐÑÒÓÔÕÖ×ØÙÚÛÜÝÞßàáâãäåæçèéêëìíîïðñòóôõö÷øùúûüýþÿ",
	"iso-8859-2":   "\u00a0Ą˘Ł¤ĽŚ§¨ŠŞŤŹ\u00adŽŻ°ą˛ł´ľśˇ¸šşťź˝žżŔÁÂĂÄĹĆÇČÉĘËĚÍÎĎĐŃŇÓÔŐÖ×ŘŮÚŰÜÝŢßŕáâăäĺćçčéęëěíîďđńňóôőö÷řůúűüýţ˙",
}

// pageCharsetNames maps other names to those of pageCharsets. As in browsers,
// Latin 1 is read as its superset windows-1252.
var pageCharsetNames = map[string]string{
	"iso-8859-1": "windows-1252", "iso8859-1": "windows-1252", "latin1": "windows-1252", "us-ascii": "windows-1252", "cp1252": "windows-1252",
	"iso8859-2": "iso-8859-2", "latin2": "iso-8859-2", "cp1250": "windows-1250", "cp1251": "windows-1251",
}

var metaCharset = regexp.MustCompile(`(?i)<meta[^>]*\bcharset\s*=\s*["']?\s*([a-z0-9_:.-]+)`)

// mostlyUTF8 reports whether a document is UTF-8, apart from fewer damaged
// bytes than it has letters outside ASCII: in another charset such letters
// form valid UTF-8 only now and then.
func mostlyUTF8(body []byte) bool {
	letters, damaged := 0, 0
	for len(body) > 0 {
		r, size := utf8.DecodeRune(body)
		if r == utf8.RuneError && size == 1 {
			damaged++
		} else if size > 1 {
			letters++
		}
		body = body[size:]
	}
	return damaged == 0 || letters > damaged
}

// DecodePage returns a web document as UTF-8. charset is the one of its
// Content-Type header; when that is empty, a <meta> element near the start of
// the document is used. A document that is UTF-8, even with a few damaged
// bytes, is kept whatever it declares, and one that declares nothing or UTF-8
// is not guessed at. For an unsupported charset the error names it and the
// document is returned as is.
func DecodePage(body []byte, charset string) ([]byte, error) {
	if mostlyUTF8(body) {
		return body, nil
	}
	if charset == "" {
		if match := metaCharset.FindSubmatch(body[:min(len(body), 4096)]); match != nil {
			charset = string(match[1])
		}
	}
	charset = strings.ToLower(strings.TrimSpace(charset))
	if name, ok := pageCharsetNames[charset]; ok {
		charset = name
	}
	if charset == "" || charset == "utf-8" || charset == "utf8" {
		return body, nil
	}
	table := []rune(pageCharsets[charset])
	if len(table) == 0 {
		return body, fmt.Errorf("unsupported page encoding %s; letters outside ASCII are lost", CleanText(charset, 40))
	}
	var out bytes.Buffer
	out.Grow(len(body) + len(body)/4)
	first := 256 - len(table)
	for _, b := range body {
		if int(b) < first {
			out.WriteRune(rune(b))
		} else {
			out.WriteRune(table[int(b)-first])
		}
	}
	return out.Bytes(), nil
}
