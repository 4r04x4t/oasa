package destination

import (
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The expected values are the published AWS examples: the signing key
// derivation example, the SigV4 test suite (get-vanilla,
// get-vanilla-query-order-key-case, get-utf8) and the S3 "Signature
// Calculations for the Authorization Header" examples.

func TestSigningKeyDerivation(t *testing.T) {
	key := SigningKey("wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "20120215", "us-east-1", "iam")
	if got := hex.EncodeToString(key); got != "f4780e2d9f65fa895f9c67b32ce1baf0b0d8a43505a000a1a9e090d414db404d" {
		t.Fatalf("signing key %s", got)
	}
}

func signature(t *testing.T, req *http.Request) string {
	t.Helper()
	auth := req.Header.Get("Authorization")
	_, sig, ok := strings.Cut(auth, "Signature=")
	if !ok {
		t.Fatalf("authorization %q", auth)
	}
	return sig
}

func TestSigV4SuiteGetVanilla(t *testing.T) {
	signer := Signer{AccessKey: "AKIDEXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", Region: "us-east-1", Service: "service"}
	now := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	for _, c := range []struct{ name, url, want string }{
		{"get-vanilla", "https://example.amazonaws.com/", "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"},
		{"get-vanilla-query-order-key-case", "https://example.amazonaws.com/?Param2=value2&Param1=value1",
			"b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500"},
		{"get-utf8", "https://example.amazonaws.com/ሴ", "8318018e0b0f223aa2bbf98705b62bb787dc9c0e678f255a891fd03141be5d85"},
	} {
		req, err := http.NewRequest(http.MethodGet, c.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := signer.Sign(req, "", now); err != nil {
			t.Fatal(err)
		}
		if got := signature(t, req); got != c.want {
			t.Errorf("%s: signature %s", c.name, got)
		}
		if !strings.Contains(req.Header.Get("Authorization"), "Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date,") {
			t.Errorf("%s: authorization %s", c.name, req.Header.Get("Authorization"))
		}
	}
}

func TestS3DocumentedExamples(t *testing.T) {
	signer := Signer{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", Region: "us-east-1",
		Service: "s3", ContentSHA256Header: true}
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	newRequest := func(method, path string) *http.Request {
		req, err := http.NewRequest(method, "https://examplebucket.s3.amazonaws.com"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	get := newRequest(http.MethodGet, "/test.txt")
	get.Header.Set("Range", "bytes=0-9")
	put := newRequest(http.MethodPut, "/test$file.text")
	put.Header.Set("Date", "Fri, 24 May 2013 00:00:00 GMT")
	put.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
	for _, c := range []struct {
		name    string
		req     *http.Request
		payload string
		want    string
	}{
		{"GET object", get, "", "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"PUT object", put, "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072",
			"98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"},
		{"GET lifecycle", newRequest(http.MethodGet, "/?lifecycle"), "", "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"GET bucket", newRequest(http.MethodGet, "/?max-keys=2&prefix=J"), "", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		if err := signer.Sign(c.req, c.payload, now); err != nil {
			t.Fatal(err)
		}
		if got := signature(t, c.req); got != c.want {
			t.Errorf("%s: signature %s", c.name, got)
		}
	}
}

func TestURIEncoding(t *testing.T) {
	for in, want := range map[string]string{"/test$file.text": "/test%24file.text", "a b": "a%20b", "~x_y-z.": "~x_y-z.", "a%20": "a%2520"} {
		if got := uriEncode(in, true); got != want {
			t.Errorf("uriEncode(%q) = %q, want %q", in, got, want)
		}
	}
	if got := uriEncode("a/b", false); got != "a%2Fb" {
		t.Errorf("query encoding keeps '/': %s", got)
	}
}
