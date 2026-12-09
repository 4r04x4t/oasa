package internetarchive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var md5Pattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

// Verify checks whether the public metadata lists a matching file checksum
// and size. A false result means it is not yet listed, not that PUT failed.
func (c *Client) Verify(ctx context.Context, item, name, md5 string, size int64) (bool, error) {
	if !safeName.MatchString(item) || !safeName.MatchString(name) || !md5Pattern.MatchString(md5) || size <= 0 {
		return false, errors.New("invalid Archive.org verification parameters")
	}
	endpoint, err := url.Parse(c.metadataEndpoint + "/" + item)
	if err != nil || !c.trusted(endpoint) {
		return false, errors.New("untrusted Archive.org metadata endpoint")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return false, errors.New("invalid Archive.org metadata request")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, errors.New("Archive.org metadata request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, errors.New("Archive.org metadata request was rejected")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024+1))
	if err != nil || len(data) > 10*1024*1024 {
		return false, errors.New("Archive.org metadata response could not be read")
	}
	var response struct {
		Files []struct {
			Name string `json:"name"`
			MD5  string `json:"md5"`
			Size string `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return false, errors.New("invalid Archive.org metadata response")
	}
	for _, file := range response.Files {
		if file.Name != name {
			continue
		}
		actualSize, err := strconv.ParseInt(file.Size, 10, 64)
		if err != nil || strings.ToLower(file.MD5) != md5 || actualSize != size {
			return false, errors.New("Archive.org file does not match local checksum and size")
		}
		return true, nil
	}
	return false, nil
}
