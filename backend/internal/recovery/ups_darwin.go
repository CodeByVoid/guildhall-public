//go:build darwin

package recovery

// NewSystemUPSReader returns the macOS `pmset -g batt` UPS reader (Master Plan 11.6, Part 23.14 A14, WP-514).
func NewSystemUPSReader() UPSReader {
	return &PmsetUPSReader{}
}
