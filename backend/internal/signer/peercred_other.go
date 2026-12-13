//go:build !darwin && !linux

package signer

import (
	"errors"
	"net"
)

func peerUIDFromConn(_ net.Conn) (uint32, error) {
	return 0, errors.New("peer credential inspection unsupported on this platform")
}
