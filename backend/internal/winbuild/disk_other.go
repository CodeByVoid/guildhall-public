//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !windows

package winbuild

import (
	"errors"
	"math"
)

// DiskStat captures capacity and free space for a build node's work volume.
type DiskStat struct {
	TotalBytes int64 `json:"total_bytes"`
	FreeBytes  int64 `json:"free_bytes"`
}

// UsedPct returns the percentage of disk currently in use in [0, 100].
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

// StatDisk returns an unsupported-platform error on unknown operating systems.
func StatDisk(_ string) (DiskStat, error) {
	return DiskStat{}, errors.New("winbuild: StatDisk not supported on this platform")
}
