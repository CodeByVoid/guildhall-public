//go:build !darwin && !linux

package targets

import "errors"

// FreeSpaceBytes returns the available bytes on the volume containing path.
func FreeSpaceBytes(string) (uint64, error) {
	return 0, errors.New("targets: statfs not supported on this platform")
}
