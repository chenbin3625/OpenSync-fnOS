//go:build !linux && !darwin

package main

import (
	"errors"
	"net"
)

func gatewayPeerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("kernel gateway credentials unavailable on this platform")
}

func withSocketUmask(fn func() error) error {
	return fn()
}
