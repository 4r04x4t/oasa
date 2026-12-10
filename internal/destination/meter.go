package destination

import (
	"errors"
	"net/http"
)

// Operation classes counted against the destination caps (usage-caps). S3
// bills uploads, lists and multipart calls as class A and HEAD and GET as
// class B; deletes are free. FTP has no operation classes.
const (
	ClassA    = "a"
	ClassB    = "b"
	ClassFree = ""
)

// ErrCapReached is wrapped by an operation a usage cap refused: nothing was
// sent, and the work waits until the next month or a higher cap.
var ErrCapReached = errors.New("a usage cap of the destination is reached")

// capMessage is the operator-safe text of a refused operation.
const capMessage = "A usage cap of the destination is reached; the work waits"

// Meter counts a store's operations and bytes and may refuse one before it
// is sent.
type Meter interface {
	// Allow returns an error wrapping ErrCapReached when one more operation
	// of class, sending upload bytes, would exceed a cap of dest.
	Allow(dest, class string, upload int64) error
	// Record counts an operation that was sent, with the bytes uploaded
	// and downloaded.
	Record(dest, class string, upload, download int64)
}

// Meterable is implemented by stores that count their operations. The meter
// is set once, before the store's first operation.
type Meterable interface {
	SetMeter(Meter)
}

// CapReached reports whether err is a refusal by a usage cap.
func CapReached(err error) bool { return errors.Is(err, ErrCapReached) }

func capError(err error) error {
	return &Error{Message: capMessage, Err: errors.Join(ErrCapReached, err)}
}

// s3Class is the billing class of an S3 request: GET of the bucket (a
// listing) and every PUT and POST are class A; HEAD and GET of an object
// are class B; DELETE is free.
func s3Class(method, key string) string {
	switch method {
	case http.MethodHead:
		return ClassB
	case http.MethodGet:
		if key == "" {
			return ClassA
		}
		return ClassB
	case http.MethodDelete:
		return ClassFree
	}
	return ClassA
}

// SetMeter sets the usage meter of the S3 store.
func (c *S3) SetMeter(m Meter) { c.meter = m }

// SetMeter sets the usage meter of the FTP store.
func (f *FTP) SetMeter(m Meter) { f.meter = m }
