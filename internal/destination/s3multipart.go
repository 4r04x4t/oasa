package destination

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// partSize keeps the part count at or below 10,000 parts of at least
// minPart, rounded up to whole MiB.
func partSize(size, minPart int64) int64 {
	part := minPart
	if need := (size + 9999) / 10000; need > part {
		const mib = 1 << 20
		part = (need + mib - 1) / mib * mib
	}
	return part
}

type completePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type completeUpload struct {
	XMLName xml.Name       `xml:"CompleteMultipartUpload"`
	Parts   []completePart `xml:"Part"`
}

// putMultipart uploads a large file in parts. The upload ID is reported
// through onPart before any part is sent; on any failure the upload is
// aborted with a fresh 30-second context.
func (c *S3) putMultipart(ctx context.Context, key, localPath string, file *os.File, info os.FileInfo, want Fingerprint,
	onPart func(MultipartState) error) (receipt Receipt, err error) {
	header := http.Header{}
	header.Set("Content-Type", contentType(key))
	header.Set("X-Amz-Meta-Oasa-Sha256", want.SHA256)
	if c.cfg.StorageClass != "" {
		header.Set("X-Amz-Storage-Class", c.cfg.StorageClass)
	}
	resp, err := c.do(ctx, s3Request{method: http.MethodPost, key: key, query: url.Values{"uploads": {""}}, header: header}, false)
	if err != nil {
		return Receipt{}, err
	}
	var initiated struct {
		UploadID string `xml:"UploadId"`
	}
	decodeErr := xml.Unmarshal(readAllLimited(resp.Body), &initiated)
	resp.Body.Close()
	if decodeErr != nil || initiated.UploadID == "" {
		return Receipt{}, &Error{Message: "The storage service did not start the multipart upload", Err: decodeErr}
	}
	uploadID := initiated.UploadID
	abort := func() {
		abortCtx, cancel := context.WithTimeout(context.Background(), c.abortTimeout)
		defer cancel()
		_ = c.abortFull(abortCtx, key, uploadID)
	}
	defer func() {
		if err != nil {
			abort()
		}
	}()
	if onPart != nil {
		if err := onPart(MultipartState{UploadID: uploadID}); err != nil {
			return Receipt{}, err
		}
	}
	size := info.Size()
	part := partSize(size, c.minPart)
	var parts []completePart
	var partDigests []byte
	for number, offset := 1, int64(0); offset < size; number, offset = number+1, offset+part {
		length := part
		if offset+length > size {
			length = size - offset
		}
		// First pass: hash the part; second pass: send it.
		section := io.NewSectionReader(file, offset, length)
		md5Digest, shaDigest := md5.New(), sha256.New()
		if _, err := io.Copy(io.MultiWriter(md5Digest, shaDigest), Throttle(ctx, section, 0)); err != nil {
			if ctx.Err() != nil {
				return Receipt{}, ctx.Err()
			}
			return Receipt{}, &Error{Permanent: true, Message: "The local file cannot be read", Err: err}
		}
		partMD5 := md5Digest.Sum(nil)
		partHeader := http.Header{}
		partHeader.Set("Content-MD5", base64.StdEncoding.EncodeToString(partMD5))
		query := url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {uploadID}}
		resp, err := c.do(ctx, s3Request{method: http.MethodPut, key: key, query: query, header: partHeader,
			payload: hex.EncodeToString(shaDigest.Sum(nil)), length: length,
			body: func() (io.Reader, error) {
				return limitUpload(ctx, io.NewSectionReader(file, offset, length), c.cfg.RateBytesPerSecond, c.shared), nil
			}}, false)
		if err != nil {
			return Receipt{}, err
		}
		etag := resp.Header.Get("ETag")
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if etag == "" {
			return Receipt{}, &Error{Message: "The storage service did not confirm a part"}
		}
		parts = append(parts, completePart{PartNumber: number, ETag: etag})
		partDigests = append(partDigests, partMD5...)
	}
	if err := unchanged(localPath, info); err != nil {
		return Receipt{}, err
	}
	body, err := xml.Marshal(completeUpload{Parts: parts})
	if err != nil {
		return Receipt{}, err
	}
	sum := sha256.Sum256(body)
	resp, err = c.do(ctx, s3Request{method: http.MethodPost, key: key, query: url.Values{"uploadId": {uploadID}},
		header: http.Header{"Content-Type": {"application/xml"}}, payload: hex.EncodeToString(sum[:]), length: int64(len(body)),
		body: func() (io.Reader, error) { return bytes.NewReader(body), nil }}, false)
	whole := md5.Sum(partDigests)
	done := Receipt{ExpectedETag: hex.EncodeToString(whole[:]) + "-" + strconv.Itoa(len(parts)), MultipartID: uploadID}
	if err != nil {
		// Only the answer may be lost: a repeated request then finds no such
		// upload, although the whole object is stored.
		if object, statErr := c.statFull(ctx, key); statErr == nil && object.Size == size &&
			(strings.EqualFold(object.ETag, done.ExpectedETag) || want.SHA256 != "" && strings.EqualFold(object.SHA256, want.SHA256)) {
			abort() // in case the object is an earlier upload of the same file
			return done, nil
		}
		return Receipt{}, err
	}
	raw := readAllLimited(resp.Body)
	resp.Body.Close()
	// A 200 response can still carry an error.
	if bytes.Contains(raw, []byte("<Error>")) {
		var e s3ErrorBody
		_ = xml.Unmarshal(raw, &e)
		return Receipt{}, s3Error(http.StatusInternalServerError, e.Code)
	}
	return done, nil
}

// Abort cancels an unfinished multipart upload of key.
func (c *S3) Abort(ctx context.Context, key, uploadID string) error {
	if uploadID == "" {
		return nil
	}
	full, err := c.fullKey(key)
	if err != nil {
		return err
	}
	return c.abortFull(ctx, full, uploadID)
}

func (c *S3) abortFull(ctx context.Context, full, uploadID string) error {
	resp, err := c.do(ctx, s3Request{method: http.MethodDelete, key: full, query: url.Values{"uploadId": {uploadID}}}, true)
	if err != nil {
		var de *Error
		if errors.As(err, &de) && strings.Contains(de.Error(), "NoSuchUpload") {
			return nil
		}
		return err
	}
	resp.Body.Close()
	return nil
}
