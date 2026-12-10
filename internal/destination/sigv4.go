package destination

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// EmptySHA256 is the SHA-256 of an empty payload.
const EmptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// Signer is AWS Signature Version 4 for one key, region and service.
type Signer struct {
	AccessKey, SecretKey, Region, Service string
	// ContentSHA256Header sends X-Amz-Content-Sha256 (needed by S3).
	ContentSHA256Header bool
}

// Sign adds X-Amz-Date, X-Amz-Content-Sha256 (for S3) and Authorization to
// req. payloadSHA256 is the hex SHA-256 of the body; now is the request
// time.
func (s Signer) Sign(req *http.Request, payloadSHA256 string, now time.Time) error {
	if s.AccessKey == "" || s.SecretKey == "" || s.Region == "" || s.Service == "" {
		return errors.New("incomplete signing credentials")
	}
	if payloadSHA256 == "" {
		payloadSHA256 = EmptySHA256
	}
	stamp := now.UTC().Format("20060102T150405Z")
	date := stamp[:8]
	req.Header.Set("X-Amz-Date", stamp)
	if s.ContentSHA256Header {
		req.Header.Set("X-Amz-Content-Sha256", payloadSHA256)
	}
	signed := signedHeaders(req)
	canonical := canonicalRequest(req, signed, payloadSHA256)
	scope := date + "/" + s.Region + "/" + s.Service + "/aws4_request"
	toSign := stringToSign(now, scope, canonical)
	signature := hex.EncodeToString(hmacSHA256(SigningKey(s.SecretKey, date, s.Region, s.Service), toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.AccessKey+"/"+scope+
		", SignedHeaders="+strings.Join(signed, ";")+", Signature="+signature)
	return nil
}

// SigningKey derives the SigV4 signing key.
func SigningKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

// signedHeaders lists the headers to sign, lower case and sorted: host,
// date, content-md5, content-type, range and every x-amz-* header.
func signedHeaders(req *http.Request) []string {
	names := []string{"host"}
	for name := range req.Header {
		lower := strings.ToLower(name)
		switch {
		case lower == "host":
		case lower == "date" || lower == "content-md5" || lower == "content-type" || lower == "range" || strings.HasPrefix(lower, "x-amz-"):
			names = append(names, lower)
		}
	}
	sort.Strings(names)
	return names
}

func canonicalHeaderValue(values []string) string {
	trimmed := make([]string, len(values))
	for i, v := range values {
		trimmed[i] = strings.Join(strings.Fields(v), " ")
	}
	return strings.Join(trimmed, ",")
}

// canonicalRequest builds the SigV4 canonical request of req.
func canonicalRequest(req *http.Request, signed []string, payload string) string {
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	var headers strings.Builder
	for _, name := range signed {
		value := host
		if name != "host" {
			value = canonicalHeaderValue(req.Header.Values(http.CanonicalHeaderKey(name)))
		}
		headers.WriteString(name + ":" + value + "\n")
	}
	path := req.URL.Path
	if path == "" {
		path = "/"
	}
	return strings.Join([]string{req.Method, uriEncode(path, true), canonicalQuery(req.URL.RawQuery),
		headers.String(), strings.Join(signed, ";"), payload}, "\n")
}

// canonicalQuery sorts the query by name, then value, each URI-encoded.
func canonicalQuery(raw string) string {
	values, _ := url.ParseQuery(raw)
	type pair struct{ k, v string }
	var pairs []pair
	for k, vs := range values {
		for _, v := range vs {
			pairs = append(pairs, pair{uriEncode(k, false), uriEncode(v, false)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func stringToSign(t time.Time, scope, canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return "AWS4-HMAC-SHA256\n" + t.UTC().Format("20060102T150405Z") + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
}

// uriEncode encodes everything except the RFC 3986 unreserved characters
// (and '/' when keepSlash is set). S3 paths are encoded exactly once.
func uriEncode(s string, keepSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && keepSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}
