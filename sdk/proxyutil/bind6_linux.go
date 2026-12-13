//go:build linux

package proxyutil

import "syscall"

// bind6Control sets IP_FREEBIND so the socket may bind an address that is routed to the host
// (a local route for the whole prefix) without being configured on an interface.
func bind6Control(_, _ string, c syscall.RawConn) error {
	var errSet error
	if errControl := c.Control(func(fd uintptr) {
		errSet = syscall.SetsockoptInt(int(fd), syscall.SOL_IP, syscall.IP_FREEBIND, 1)
	}); errControl != nil {
		return errControl
	}
	return errSet
}
