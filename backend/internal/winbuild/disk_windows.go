//go:build windows

package winbuild

import (
	"fmt"
	"math"
	"path/filepath"

	"golang.org/x/sys/windows"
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

// StatDisk measures total and caller-available disk bytes for path using Windows GetDiskFreeSpaceEx.
func StatDisk(path string) (DiskStat, error) {
	target := path
	for {
		ptr, err := windows.UTF16PtrFromString(target)
		if err != nil {
			return DiskStat{}, fmt.Errorf("winbuild: utf16 path %q: %w", target, err)
		}
		var freeAvail, total, totalFree uint64
		if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvail, &total, &totalFree); err == nil {
			if freeAvail > total {
				freeAvail = total
			}
			return DiskStat{
				TotalBytes: int64(min(total, uint64(math.MaxInt64))),
				FreeBytes:  int64(min(freeAvail, uint64(math.MaxInt64))),
			}, nil
		}
		parent := filepath.Dir(target)
		if parent == target || parent == "" {
			return DiskStat{}, fmt.Errorf("winbuild: GetDiskFreeSpaceEx %q failed", path)
		}
		target = parent
	}
}
