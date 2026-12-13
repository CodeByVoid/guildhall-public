//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !windows

package node

import (
	"errors"
	"math"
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

// StatDisk is a fallback stub on non-Unix platforms (WP-118 implements Windows GetDiskFreeSpaceEx).
func StatDisk(_ string) (DiskStat, error) {
	return DiskStat{}, errors.New("node: StatDisk not implemented on this platform")
}
