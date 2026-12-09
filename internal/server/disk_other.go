//go:build !linux

package server

import "errors"

func diskSpace(string) (uint64, uint64, error) {
	return 0, 0, errors.New("disk space reporting is not supported on this platform")
}
