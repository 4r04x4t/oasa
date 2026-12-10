package destination

import "time"

// SetS3TestLimits lowers the multipart threshold, the part size and the
// retry wait in tests; 0 keeps a value.
func SetS3TestLimits(c *S3, singleLimit, minPart int64, retryBase time.Duration) {
	if singleLimit > 0 {
		c.singleLimit = singleLimit
	}
	if minPart > 0 {
		c.minPart = minPart
	}
	if retryBase > 0 {
		c.retryBase = retryBase
	}
}
