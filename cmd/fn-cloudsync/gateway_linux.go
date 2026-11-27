package main

import (
	"net"

	"golang.org/x/sys/unix"
)

func gatewayPeerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var readErr error
	if err := raw.Control(func(fd uintptr) {
		cred, readErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if readErr != nil {
		return 0, readErr
	}
	return cred.Uid, nil
}
