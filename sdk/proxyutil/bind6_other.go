//go:build !linux

package proxyutil

import "syscall"

// bind6Control is a no-op where IP_FREEBIND does not exist: the source address must then be
// configured on an interface.
func bind6Control(_, _ string, _ syscall.RawConn) error {
	return nil
}
