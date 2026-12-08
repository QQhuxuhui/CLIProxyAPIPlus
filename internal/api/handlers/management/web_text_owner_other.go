//go:build !linux

package management

import "errors"

// matchConfigFileAccess cannot verify file ownership and ACLs on this
// platform; the caller rewrites the config file in place instead.
func matchConfigFileAccess(string, string) error {
	return errors.New("config file access cannot be preserved on this platform")
}
