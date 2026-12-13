//go:build darwin

package mempressure

/*
#include <stdint.h>
#include <sys/types.h>
#include <sys/sysctl.h>
#include <mach/mach.h>
#include <mach/mach_host.h>
#include <mach/vm_statistics.h>

typedef struct {
	uint32_t pressure_level;
	uint64_t mem_total;
	uint64_t mem_used;
	uint64_t swap_total;
	uint64_t swap_used;
	uint64_t compressed_bytes;
	uint64_t swapout_bytes;
	int      err_code;
} darwin_mem_sample;

static int read_darwin_mem(darwin_mem_sample *out) {
	out->pressure_level = 1;
	out->mem_total = 0;
	out->mem_used = 0;
	out->swap_total = 0;
	out->swap_used = 0;
	out->compressed_bytes = 0;
	out->swapout_bytes = 0;
	out->err_code = 0;

	uint32_t level = 1;
	size_t sz = sizeof(level);
	if (sysctlbyname("kern.memorystatus_vm_pressure_level", &level, &sz, NULL, 0) == 0) {
		out->pressure_level = level;
	}

	uint64_t memsize = 0;
	sz = sizeof(memsize);
	if (sysctlbyname("hw.memsize", &memsize, &sz, NULL, 0) == 0) {
		out->mem_total = memsize;
	}

	struct xsw_usage sw;
	sz = sizeof(sw);
	if (sysctlbyname("vm.swapusage", &sw, &sz, NULL, 0) != 0) {
		out->err_code = 1;
		return -1;
	}
	out->swap_total = sw.xsu_total;
	out->swap_used = sw.xsu_used;

	vm_statistics64_data_t vs;
	mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
	kern_return_t kr = host_statistics64(mach_host_self(), HOST_VM_INFO64, (host_info64_t)&vs, &count);
	if (kr != KERN_SUCCESS) {
		out->err_code = 2;
		return -2;
	}
	uint64_t page = (uint64_t)vm_kernel_page_size;
	out->compressed_bytes = (uint64_t)vs.compressor_page_count * page;
	out->swapout_bytes = (uint64_t)vs.swapouts * page;
	uint64_t active_pages = (uint64_t)vs.active_count + (uint64_t)vs.wire_count + (uint64_t)vs.compressor_page_count;
	out->mem_used = active_pages * page;
	return 0;
}
*/
import "C"

import (
	"context"
	"fmt"
	"time"
)

// SystemSampler returns the macOS sampler reading kern.memorystatus_vm_pressure_level,
// vm.swapusage and host_statistics64(HOST_VM_INFO64) (Dev Plan §19.5).
func SystemSampler() Sampler { return darwinSampler{} }

type darwinSampler struct{}

func (darwinSampler) Sample(_ context.Context) (Sample, error) {
	var raw C.darwin_mem_sample
	if rc := C.read_darwin_mem(&raw); rc != 0 {
		return Sample{}, fmt.Errorf("mempressure: darwin sample failed (code %d)", int(raw.err_code))
	}
	return Sample{
		At:              time.Now(),
		Pressure:        pressureFromDarwin(uint32(raw.pressure_level)),
		UsedBytes:       uint64(raw.mem_used),
		TotalBytes:      uint64(raw.mem_total),
		SwapUsedBytes:   uint64(raw.swap_used),
		SwapTotalBytes:  uint64(raw.swap_total),
		CompressedBytes: uint64(raw.compressed_bytes),
		SwapOutBytes:    uint64(raw.swapout_bytes),
	}, nil
}

func pressureFromDarwin(v uint32) PressureLevel {
	switch {
	case v >= 4:
		return PressureCritical
	case v >= 2:
		return PressureWarn
	default:
		return PressureNormal
	}
}
