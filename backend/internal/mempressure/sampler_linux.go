//go:build linux

package mempressure

import (
	"context"
	"fmt"
	"os"
	"time"
)

// SystemSampler returns the Linux fallback sampler reading /proc/meminfo and /proc/vmstat.
func SystemSampler() Sampler { return linuxSampler{} }

type linuxSampler struct{}

func (linuxSampler) Sample(_ context.Context) (Sample, error) {
	mf, err := os.Open("/proc/meminfo")
	if err != nil {
		return Sample{}, fmt.Errorf("mempressure: open /proc/meminfo: %w", err)
	}
	defer func() { _ = mf.Close() }()

	memTotal, memAvail, swapTotal, swapFree, err := parseLinuxMeminfo(mf)
	if err != nil {
		return Sample{}, err
	}
	var swapUsed uint64
	if swapTotal > swapFree {
		swapUsed = swapTotal - swapFree
	}
	var memUsed uint64
	if memTotal > memAvail {
		memUsed = memTotal - memAvail
	}

	var swapOutBytes uint64
	if vf, err := os.Open("/proc/vmstat"); err == nil {
		swapOutPages := parseLinuxVMStatSwapouts(vf)
		_ = vf.Close()
		swapOutBytes = swapOutPages * uint64(os.Getpagesize())
	}

	return Sample{
		At:             time.Now(),
		Pressure:       PressureNormal,
		UsedBytes:      memUsed,
		TotalBytes:     memTotal,
		SwapUsedBytes:  swapUsed,
		SwapTotalBytes: swapTotal,
		SwapOutBytes:   swapOutBytes,
	}, nil
}
