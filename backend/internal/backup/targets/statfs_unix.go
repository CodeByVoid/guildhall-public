//go:build darwin || linux

package targets

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// FreeSpaceBytes returns the available bytes for unprivileged users on the volume containing path.
func FreeSpaceBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("targets: statfs %s: %w", path, err)
	}
	return st.Bavail * uint64(st.Bsize), nil
}
