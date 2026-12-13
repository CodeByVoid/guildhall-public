//go:build !darwin

package profile

import (
	"fmt"
	"os"
	"strconv"
)

// envOverride wraps a probe so CI and the fake hub can pose as any hardware (Dev Plan §19.2). It is
// not built on macOS, so a real hub always measures itself.
type envOverride struct{ next Probe }

func (e envOverride) MemBytes() (uint64, error) {
	if v, ok, err := envBytes("GUILDHALL_FAKE_MEMSIZE"); ok || err != nil {
		return v, err
	}
	return e.next.MemBytes()
}

func (e envOverride) VolumeBytes(path string) (uint64, error) {
	if v, ok, err := envBytes("GUILDHALL_FAKE_DISK"); ok || err != nil {
		return v, err
	}
	return e.next.VolumeBytes(path)
}

func envBytes(name string) (uint64, bool, error) {
	s, ok := os.LookupEnv(name)
	if !ok || s == "" {
		return 0, false, nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, true, fmt.Errorf("%s: %w", name, err)
	}
	return v, true, nil
}
