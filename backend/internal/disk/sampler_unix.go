//go:build unix

package disk

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// SystemSampler reads volume capacity and unprivileged available space via unix.Statfs.
// Using Bavail counts APFS purgeable space as used for safety (Master Plan 12.6).
func SystemSampler() Sampler { return unixSampler{} }

type unixSampler struct{}

func (unixSampler) Sample(_ context.Context, path string) (Sample, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return Sample{}, fmt.Errorf("disk: statfs %s: %w", path, err)
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	free := st.Bavail * bsize
	var used uint64
	if total > free {
		used = total - free
	}
	return Sample{
		At:         time.Now(),
		Path:       path,
		TotalBytes: total,
		FreeBytes:  free,
		UsedBytes:  used,
	}, nil
}
