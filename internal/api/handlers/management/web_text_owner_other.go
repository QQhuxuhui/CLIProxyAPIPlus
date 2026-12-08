//go:build !linux

package management

import "errors"

// matchConfigFileAccess cannot carry the target's owner and access control
// (for example a Windows DACL that disabled inheritance) over to a new file on
// this platform, so replacing the file could widen who can read it. Returning
// an error makes the caller rewrite the config file in place, like the other
// management saves do.
func matchConfigFileAccess(string, string) error {
	return errors.New("config file access cannot be preserved on this platform")
}
