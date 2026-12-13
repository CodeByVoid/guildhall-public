//go:build darwin || linux

package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

type diskUsage struct {
	TotalBytes uint64
	FreeBytes  uint64
	UsedPct    float64
}

func readDiskUsage(path string) (diskUsage, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return diskUsage{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	total := st.Blocks * uint64(st.Bsize)
	avail := st.Bavail * uint64(st.Bsize)
	var usedPct float64
	if total > 0 {
		used := total - avail
		usedPct = float64(used) * 100.0 / float64(total)
	}
	return diskUsage{TotalBytes: total, FreeBytes: avail, UsedPct: usedPct}, nil
}
