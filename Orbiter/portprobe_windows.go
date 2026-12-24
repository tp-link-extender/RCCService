package main

import (
	"net"
	"syscall"
)

// Windows allows some overlapping binds unless the probe explicitly requests exclusive address use.
var portProbe = net.ListenConfig{
	Control: func(network, address string, conn syscall.RawConn) error {
		const soExclusiveAddrUse = ^syscall.SO_REUSEADDR

		var sockErr error

		if err := conn.Control(func(fd uintptr) {
			sockErr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, soExclusiveAddrUse, 1)
		}); err != nil {
			return err
		}

		return sockErr
	},
}
