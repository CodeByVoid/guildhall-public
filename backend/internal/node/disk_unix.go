//go:build darwin || linux || freebsd || openbsd || netbsd

package node

import (
	"fmt"
	"math"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// DiskStat represents filesystem capacity and availability on the node's work volume.
type DiskStat struct {
	TotalBytes int64 `json:"total_bytes"`
	FreeBytes  int64 `json:"free_bytes"`
}

// UsedPct returns the percentage of disk space currently in use in [0, 100].
func (d DiskStat) UsedPct() float64 {
	if d.TotalBytes <= 0 {
		return 0
	}
	used := d.TotalBytes - d.FreeBytes
	if used < 0 {
		used = 0
	}
	pct := float64(used) * 100.0 / float64(d.TotalBytes)
	if pct > 100 {
		pct = 100
	}
	return math.Round(pct*100) / 100
}

// IsLow reports whether disk usage meets or exceeds thresholdPct (default 85%).
func (d DiskStat) IsLow(thresholdPct float64) bool {
	if thresholdPct <= 0 {
		thresholdPct = DefaultDiskGuardPct
	}
	if d.TotalBytes <= 0 {
		return false
	}
	return d.UsedPct() >= thresholdPct
}

// DiskStatFunc measures filesystem space for a path (injectable for deterministic tests).
type DiskStatFunc func(path string) (DiskStat, error)

// StatDisk measures total and non-root available disk bytes for path using unix.Statfs.
func StatDisk(path string) (DiskStat, error) {
	target := path
	for {
		var st unix.Statfs_t
		if err := unix.Statfs(target, &st); err == nil {
			bsize := uint64(st.Bsize)
			total := st.Blocks * bsize
			avail := st.Bavail * bsize
			if avail > total {
				avail = total
			}
			return DiskStat{
				TotalBytes: int64(min(total, uint64(math.MaxInt64))),
				FreeBytes:  int64(min(avail, uint64(math.MaxInt64))),
			}, nil
		}
		parent := filepath.Dir(target)
		if parent == target || parent == "" {
			var st unix.Statfs_t
			if err := unix.Statfs(path, &st); err != nil {
				return DiskStat{}, fmt.Errorf("node: statfs %q: %w", path, err)
			}
			bsize := uint64(st.Bsize)
			total := st.Blocks * bsize
			avail := st.Bavail * bsize
			if avail > total {
				avail = total
			}
			return DiskStat{
				TotalBytes: int64(min(total, uint64(math.MaxInt64))),
				FreeBytes:  int64(min(avail, uint64(math.MaxInt64))),
			}, nil
		}
		target = parent
	}
}
