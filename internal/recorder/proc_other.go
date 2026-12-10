//go:build !linux

package recorder

import (
	"errors"
	"time"
)

func processCPU(int) (time.Duration, error) {
	return 0, errors.New("process CPU usage is only measured on Linux")
}
