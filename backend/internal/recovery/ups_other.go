//go:build !darwin

package recovery

// NewSystemUPSReader gracefully returns NoopUPSReader ("not_detected") on non-macOS hosts
// such as Linux CI where macOS `pmset` is unavailable (WP-514 cross-platform safety).
func NewSystemUPSReader() UPSReader {
	return NoopUPSReader{}
}
