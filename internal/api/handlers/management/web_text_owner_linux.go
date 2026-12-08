//go:build linux

package management

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// matchConfigFileAccess gives the temp file the owner and group of target so
// a rename keeps who can read the config (a setgid parent directory would
// otherwise hand the new file its own group). A target with POSIX ACLs cannot
// be reproduced here and is reported as an error, so the caller rewrites the
// file in place instead of replacing it.
func matchConfigFileAccess(tmpName, target string) error {
	info, errStat := os.Stat(target)
	if errStat != nil {
		if errors.Is(errStat, os.ErrNotExist) {
			return nil
		}
		return errStat
	}
	if size, errACL := syscall.Getxattr(target, "system.posix_acl_access", nil); errACL == nil && size > 0 {
		return fmt.Errorf("config file has a POSIX ACL")
	}
	// The temp file may inherit a default ACL of the directory that grants
	// other principals access; such a file must not become the config.
	if size, errACL := syscall.Getxattr(tmpName, "system.posix_acl_access", nil); errACL == nil && size > 0 {
		return fmt.Errorf("temporary config file inherited a POSIX ACL")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("config file owner is unavailable")
	}
	tmpInfo, errTmp := os.Stat(tmpName)
	if errTmp != nil {
		return errTmp
	}
	if tst, okTmp := tmpInfo.Sys().(*syscall.Stat_t); okTmp && tst.Uid == st.Uid && tst.Gid == st.Gid {
		return nil
	}
	if errChown := os.Chown(tmpName, int(st.Uid), int(st.Gid)); errChown != nil {
		return fmt.Errorf("keep config file owner: %w", errChown)
	}
	return nil
}
