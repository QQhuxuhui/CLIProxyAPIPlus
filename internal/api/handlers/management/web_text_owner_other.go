//go:build !linux

package management

// matchConfigFileAccess keeps the platform's default replace behaviour: the
// owner/group and ACL checks rely on Linux interfaces.
func matchConfigFileAccess(string, string) error { return nil }
