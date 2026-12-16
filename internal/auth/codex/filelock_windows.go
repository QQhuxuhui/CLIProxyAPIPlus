//go:build windows

package codex

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var (
	modkernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modkernel32.NewProc("LockFileEx")
	procUnlockFileEx = modkernel32.NewProc("UnlockFileEx")
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errorLockViolation      = syscall.Errno(33)
)

// acquireFileLock takes an exclusive lock on path. A non-blocking call returns errSIWCLockHeld
// when another holder exists.
func acquireFileLock(path string, block bool) (func(), error) {
	f, errOpen := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if errOpen != nil {
		return nil, fmt.Errorf("open lock file: %w", errOpen)
	}
	flags := uintptr(lockfileExclusiveLock)
	if !block {
		flags |= lockfileFailImmediately
	}
	var overlapped syscall.Overlapped
	r1, _, errLock := procLockFileEx.Call(f.Fd(), flags, 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
	if r1 == 0 {
		_ = f.Close()
		if !block && errors.Is(errLock, errorLockViolation) {
			return nil, errSIWCLockHeld
		}
		return nil, fmt.Errorf("lock file: %w", errLock)
	}
	return func() {
		var ov syscall.Overlapped
		_, _, _ = procUnlockFileEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
		_ = f.Close()
	}, nil
}
