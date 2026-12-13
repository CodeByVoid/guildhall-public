//go:build !unix

package secrets

func tryMlock([]byte) bool { return false }
func tryMunlock([]byte)    {}
