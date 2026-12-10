package internetarchive

import (
	"context"
	"errors"
	"regexp"
)

var md5Pattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

// Verify checks whether the public metadata lists a matching file checksum
// and size. A false result means it is not yet listed, not that PUT failed.
func (c *Client) Verify(ctx context.Context, item, name, md5 string, size int64) (bool, error) {
	if !safeName.MatchString(item) || !safeName.MatchString(name) || !md5Pattern.MatchString(md5) || size <= 0 {
		return false, errors.New("invalid Archive.org verification parameters")
	}
	remote, err := c.ItemMetadata(ctx, item)
	if err != nil {
		return false, err
	}
	for _, file := range remote.Files {
		if file.Name != name {
			continue
		}
		if file.MD5 != md5 || file.Size != size {
			return false, errors.New("Archive.org file does not match local checksum and size")
		}
		return true, nil
	}
	return false, nil
}
