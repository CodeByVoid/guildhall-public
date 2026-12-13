//go:build !darwin && !linux

package main

import "errors"

type diskUsage struct {
	TotalBytes uint64
	FreeBytes  uint64
	UsedPct    float64
}

func readDiskUsage(string) (diskUsage, error) {
	return diskUsage{}, errors.New("disk statfs not supported on this platform")
}
