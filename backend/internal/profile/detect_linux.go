//go:build linux

package profile

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// SystemProbe returns the Linux probe used by CI and Linux build nodes: /proc/meminfo and statfs.
// GUILDHALL_FAKE_MEMSIZE and GUILDHALL_FAKE_DISK (bytes) replace the readings when set (Dev Plan §19.2).
func SystemProbe() Probe { return envOverride{linuxProbe{}} }

type linuxProbe struct{}

func (linuxProbe) MemBytes() (n uint64, err error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, fmt.Errorf("open /proc/meminfo: %w", err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close /proc/meminfo: %w", cerr)
		}
	}()
	return parseMeminfo(f)
}

func (linuxProbe) VolumeBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	return st.Blocks * uint64(st.Bsize), nil
}
