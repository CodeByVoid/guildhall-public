//go:build !darwin && !linux

package profile

import (
	"errors"
	"fmt"
	"runtime"
)

// SystemProbe on other systems reads only GUILDHALL_FAKE_MEMSIZE and GUILDHALL_FAKE_DISK.
func SystemProbe() Probe { return envOverride{unsupported{}} }

type unsupported struct{}

var errUnsupported = errors.New("hardware detection not supported")

func (unsupported) MemBytes() (uint64, error) {
	return 0, fmt.Errorf("%w on %s", errUnsupported, runtime.GOOS)
}

func (unsupported) VolumeBytes(string) (uint64, error) {
	return 0, fmt.Errorf("%w on %s", errUnsupported, runtime.GOOS)
}
