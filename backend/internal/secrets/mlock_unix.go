//go:build unix

package secrets

import "golang.org/x/sys/unix"

// tryMlock best-effort locks the master key page in memory (Master Plan C8).
// Returns true if Mlock succeeded and Munlock should be called before release.
func tryMlock(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	return unix.Mlock(b) == nil
}

func tryMunlock(b []byte) {
	if len(b) == 0 {
		return
	}
	_ = unix.Munlock(b)
}
