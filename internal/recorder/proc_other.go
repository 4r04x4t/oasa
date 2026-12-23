//go:build !linux

package recorder

import (
	"errors"
	"os/exec"
	"time"
)

func processCPU(int) (time.Duration, error) {
	return 0, errors.New("process CPU usage is only measured on Linux")
}

// tieToParent has no equivalent outside Linux: an FFmpeg whose OASA process
// was killed must be ended by hand.
func tieToParent(*exec.Cmd) (release func()) { return func() {} }
