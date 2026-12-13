package mempressure

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

func parseLinuxMeminfo(r io.Reader) (memTotal, memAvail, swapTotal, swapFree uint64, err error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, perr := strconv.ParseUint(fields[1], 10, 64)
		if perr != nil {
			continue
		}
		bytes := v * 1024 // /proc/meminfo reports kB (KiB)
		switch fields[0] {
		case "MemTotal:":
			memTotal = bytes
		case "MemAvailable:":
			memAvail = bytes
		case "SwapTotal:":
			swapTotal = bytes
		case "SwapFree:":
			swapFree = bytes
		}
	}
	if err := sc.Err(); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("mempressure: read /proc/meminfo: %w", err)
	}
	return memTotal, memAvail, swapTotal, swapFree, nil
}

func parseLinuxVMStatSwapouts(r io.Reader) uint64 {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[0] == "pswpout" {
			if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return v
			}
		}
	}
	return 0
}
