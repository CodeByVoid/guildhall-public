//go:build !unix

package procwatch

import "context"

type nopSigningOpenerScanner struct{}

// SystemSigningOpenerScanner returns a no-op signing volume opener scanner on non-Unix hosts.
func SystemSigningOpenerScanner() SigningOpenerScanner {
	return nopSigningOpenerScanner{}
}

func (nopSigningOpenerScanner) Openers(context.Context, string) ([]SigningOpener, error) {
	return nil, nil
}
