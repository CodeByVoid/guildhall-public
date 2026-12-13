//go:build !darwin && !linux

package mempressure

import (
	"context"
	"time"
)

// SystemSampler returns a no-op fallback sampler for platforms without macOS or Linux VM stats.
func SystemSampler() Sampler { return fallbackSampler{} }

type fallbackSampler struct{}

func (fallbackSampler) Sample(_ context.Context) (Sample, error) {
	return Sample{
		At:       time.Now(),
		Pressure: PressureNormal,
	}, nil
}
