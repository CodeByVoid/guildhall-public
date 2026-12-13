//go:build darwin

package profile

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// SystemProbe returns the macOS probe: sysctl hw.memsize and statfs (Master Plan 21.3).
func SystemProbe() Probe { return darwinProbe{} }

type darwinProbe struct{}

func (darwinProbe) MemBytes() (uint64, error) {
	n, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, fmt.Errorf("sysctl hw.memsize: %w", err)
	}
	return n, nil
}

func (darwinProbe) VolumeBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	return st.Blocks * uint64(st.Bsize), nil
}
