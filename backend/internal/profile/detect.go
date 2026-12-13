package profile

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Probe reads the hardware facts the profile depends on. SystemProbe returns the platform probe;
// tests inject fixed values.
type Probe interface {
	// MemBytes returns the physical memory in bytes (hw.memsize on macOS).
	MemBytes() (uint64, error)
	// VolumeBytes returns the capacity of the volume holding path (statfs f_blocks * f_bsize).
	VolumeBytes(path string) (uint64, error)
}

// parseMeminfo returns MemTotal from /proc/meminfo content, in bytes.
func parseMeminfo(r io.Reader) (uint64, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "MemTotal:" {
			continue
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse MemTotal %q: %w", fields[1], err)
		}
		if len(fields) > 2 && fields[2] != "kB" {
			return 0, fmt.Errorf("parse MemTotal: unexpected unit %q", fields[2])
		}
		return kb << 10, nil
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("read meminfo: %w", err)
	}
	return 0, fmt.Errorf("meminfo has no MemTotal line")
}
