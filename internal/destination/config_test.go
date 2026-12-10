package destination

import (
	"strings"
	"testing"
)

func TestParseS3Config(t *testing.T) {
	base := S3Config{Endpoint: "https://s3.eu-central-1.amazonaws.com", Bucket: "my-bucket", AccessKey: "AK", SecretKey: "SK"}
	with := func(f func(*S3Config)) S3Config { c := base; f(&c); return c }
	for _, c := range []struct {
		name   string
		config S3Config
		ok     bool
		region string
	}{
		{"aws", base, true, "eu-central-1"},
		{"aws dash", with(func(c *S3Config) { c.Endpoint = "https://s3-us-west-2.amazonaws.com" }), true, "us-west-2"},
		{"r2", with(func(c *S3Config) { c.Endpoint = "https://abc123.r2.cloudflarestorage.com" }), true, "auto"},
		{"b2", with(func(c *S3Config) { c.Endpoint = "https://s3.eu-central-003.backblazeb2.com" }), true, "eu-central-003"},
		{"spaces", with(func(c *S3Config) { c.Endpoint = "https://fra1.digitaloceanspaces.com" }), true, "fra1"},
		{"gcs", with(func(c *S3Config) { c.Endpoint = "https://storage.googleapis.com" }), true, "auto"},
		{"minio", with(func(c *S3Config) { c.Endpoint = "http://127.0.0.1:9000" }), true, "us-east-1"},
		{"explicit region", with(func(c *S3Config) { c.Region = "eu-west-1" }), true, "eu-west-1"},
		{"http private", with(func(c *S3Config) { c.Endpoint = "http://10.1.2.3:9000" }), true, "us-east-1"},
		{"http localhost", with(func(c *S3Config) { c.Endpoint = "http://localhost:9000" }), true, "us-east-1"},
		{"http public", with(func(c *S3Config) { c.Endpoint = "http://s3.amazonaws.com" }), false, ""},
		{"endpoint path", with(func(c *S3Config) { c.Endpoint = "https://s3.amazonaws.com/bucket" }), false, ""},
		{"endpoint userinfo", with(func(c *S3Config) { c.Endpoint = "https://a:b@s3.amazonaws.com" }), false, ""},
		{"upper bucket", with(func(c *S3Config) { c.Bucket = "MyBucket" }), false, ""},
		{"short bucket", with(func(c *S3Config) { c.Bucket = "ab" }), false, ""},
		{"dotted bucket", with(func(c *S3Config) { c.Bucket = "a..b" }), false, ""},
		{"bad prefix", with(func(c *S3Config) { c.Prefix = "../x" }), false, ""},
		{"bad class", with(func(c *S3Config) { c.StorageClass = "standard ia" }), false, ""},
		{"glacier download", with(func(c *S3Config) { c.StorageClass, c.Verify = "GLACIER", "download" }), false, ""},
		{"control in key", with(func(c *S3Config) { c.SecretKey = "a\nb" }), false, ""},
		{"addressing", with(func(c *S3Config) { c.Addressing = "sideways" }), false, ""},
	} {
		got, err := ParseS3Config(c.config)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v", c.name, err)
			continue
		}
		if c.ok && got.Region != c.region {
			t.Errorf("%s: region %q", c.name, got.Region)
		}
	}
	virtual, _ := NewS3(base)
	path, _ := NewS3(with(func(c *S3Config) { c.Bucket = "my.bucket" }))
	minio, _ := NewS3(with(func(c *S3Config) { c.Endpoint = "http://127.0.0.1:9000" }))
	if !virtual.virtual || path.virtual || minio.virtual {
		t.Fatal("auto addressing: virtual only for AWS buckets without dots")
	}
	if u := minio.objectURL("a b/c$.mp3", nil); u.String() != "http://127.0.0.1:9000/my-bucket/a%20b/c%24.mp3" {
		t.Fatalf("path-style URL %s", u)
	}
	if u := virtual.objectURL("x.mp3", nil); u.Host != "my-bucket.s3.eu-central-1.amazonaws.com" {
		t.Fatalf("virtual URL %s", u)
	}
}

func TestParseFTPConfig(t *testing.T) {
	base := FTPConfig{URL: "ftp://ftp.example.com/archive", User: "u", Password: "p"}
	with := func(f func(*FTPConfig)) FTPConfig { c := base; f(&c); return c }
	for _, c := range []struct {
		name   string
		config FTPConfig
		ok     bool
		hint   string
	}{
		{"defaults", base, true, ""},
		{"plain", with(func(c *FTPConfig) { c.TLS = "none" }), true, ""},
		{"pin", with(func(c *FTPConfig) { c.CertSHA256 = strings.Repeat("Ab", 32) }), true, ""},
		{"ftps", with(func(c *FTPConfig) { c.URL = "ftps://ftp.example.com/" }), false, "explicit"},
		{"userinfo", with(func(c *FTPConfig) { c.URL = "ftp://u:p@ftp.example.com/" }), false, "OASA_FTP_USER"},
		{"bad pin", with(func(c *FTPConfig) { c.CertSHA256 = "abc" }), false, ""},
		{"crlf user", with(func(c *FTPConfig) { c.User = "u\r\nDELE x" }), false, ""},
		{"bad folder", with(func(c *FTPConfig) { c.URL = "ftp://ftp.example.com/a b" }), false, ""},
		{"bad port", with(func(c *FTPConfig) { c.URL = "ftp://ftp.example.com:70000/" }), false, ""},
		{"bad verify", with(func(c *FTPConfig) { c.Verify = "hash" }), false, ""},
	} {
		got, err := ParseFTPConfig(c.config)
		if (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), c.hint) {
			t.Errorf("%s: err %v", c.name, err)
		}
		if c.ok && (got.TLS == "" || got.Verify == "") {
			t.Errorf("%s: defaults %+v", c.name, got)
		}
	}
}

func TestKeysAndLookup(t *testing.T) {
	for key, ok := range map[string]bool{"daily/a/2026/x.mp3": true, ".oasa-probe-1.txt": true, "a//b": false, "../a": false,
		"a/../b": false, "a/./b": false, "/a": false, "a/": false, "a b": false, "": false} {
		if ValidKey(key) != ok {
			t.Errorf("ValidKey(%q) != %v", key, ok)
		}
	}
	if key, err := JoinKey("oasa", "daily", "x.mp3"); err != nil || key != "oasa/daily/x.mp3" {
		t.Fatal(key, err)
	}
	env := map[string]string{"OASA_S3_ENDPOINT": "https://s3.eu-central-1.amazonaws.com", "OASA_S3_BUCKET": "b-1"}
	get := func(k string) string { return env[k] }
	if _, err := FromLookup(get); err == nil || !strings.Contains(err.Error(), "configured together") {
		t.Fatalf("partial S3: %v", err)
	}
	env["OASA_S3_ACCESS_KEY"], env["OASA_S3_SECRET_KEY"] = "a", "s"
	env["OASA_FTP_URL"], env["OASA_FTP_USER"], env["OASA_FTP_PASSWORD"], env["OASA_FTP_TLS"] = "ftp://h/", "u", "p", "none"
	stores, err := FromLookup(get)
	if err != nil || stores[NameS3] == nil || stores[NameFTP] == nil {
		t.Fatalf("full: %v %v", stores, err)
	}
	if stores[NameFTP].Info().Encrypted {
		t.Fatal("plain FTP marked encrypted")
	}
	env["OASA_DESTINATION_KBPS"] = "-1"
	if _, err := FromLookup(get); err == nil {
		t.Fatal("negative bandwidth accepted")
	}
}
