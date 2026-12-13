//go:build !unix

package disk

import (
	"context"
	"errors"
)

// SystemSampler returns an error on platforms without unix.Statfs unless an explicit Sampler is injected.
func SystemSampler() Sampler { return unsupportedSampler{} }

type unsupportedSampler struct{}

func (unsupportedSampler) Sample(_ context.Context, path string) (Sample, error) {
	return Sample{}, errors.New("disk: statfs not supported on this platform for " + path)
}
