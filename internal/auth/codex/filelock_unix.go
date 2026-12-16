//go:build !windows

package codex

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// acquireFileLock takes an exclusive advisory lock on path. A non-blocking call returns
// errSIWCLockHeld when another holder exists.
func acquireFileLock(path string, block bool) (func(), error) {
	f, errOpen := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if errOpen != nil {
		return nil, fmt.Errorf("open lock file: %w", errOpen)
	}
	mode := syscall.LOCK_EX
	if !block {
		mode |= syscall.LOCK_NB
	}
	for {
		errLock := syscall.Flock(int(f.Fd()), mode)
		if errLock == nil {
			break
		}
		if errors.Is(errLock, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		if !block && errors.Is(errLock, syscall.EWOULDBLOCK) {
			return nil, errSIWCLockHeld
		}
		return nil, fmt.Errorf("lock file: %w", errLock)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
