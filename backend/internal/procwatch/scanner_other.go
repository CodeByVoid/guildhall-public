//go:build !unix

package procwatch

import "context"

type nopProcessScanner struct{}

// SystemProcessScanner returns a no-op scanner on non-Unix hosts (Guild Hall hubs run on macOS/Unix).
func SystemProcessScanner(_ int) ProcessScanner {
	return nopProcessScanner{}
}

func (nopProcessScanner) List(context.Context) ([]ProcessInfo, error) {
	return nil, nil
}
