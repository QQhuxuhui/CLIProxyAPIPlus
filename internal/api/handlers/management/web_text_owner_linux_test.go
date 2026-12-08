//go:build linux

package management

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestMatchConfigFileAccessKeepsOwnerAndGroup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	tmp := filepath.Join(dir, "tmp")
	if err := os.WriteFile(target, []byte("a"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		// As root, give the target a different group and expect the temp file to follow.
		if err := os.Chown(target, 0, 12345); err != nil {
			t.Fatal(err)
		}
	}
	if err := matchConfigFileAccess(tmp, target); err != nil {
		t.Fatalf("matchConfigFileAccess: %v", err)
	}
	ti, _ := os.Stat(target)
	mi, _ := os.Stat(tmp)
	ts, ms := ti.Sys().(*syscall.Stat_t), mi.Sys().(*syscall.Stat_t)
	if ts.Uid != ms.Uid || ts.Gid != ms.Gid {
		t.Fatalf("owner %d:%d, want %d:%d", ms.Uid, ms.Gid, ts.Uid, ts.Gid)
	}
}

func TestMatchConfigFileAccessRejectsInheritedACL(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	tmp := filepath.Join(dir, "tmp")
	if err := os.WriteFile(target, []byte("a"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Minimal POSIX ACL xattr: header version 2 + user_obj/group_obj/mask/other
	// plus one named group entry granting read.
	acl := []byte{2, 0, 0, 0,
		1, 0, 6, 0, 0xff, 0xff, 0xff, 0xff, // ACL_USER_OBJ rw-
		4, 0, 4, 0, 0xff, 0xff, 0xff, 0xff, // ACL_GROUP_OBJ r--
		8, 0, 4, 0, 0x39, 0x30, 0, 0, // ACL_GROUP 12345 r--
		0x10, 0, 4, 0, 0xff, 0xff, 0xff, 0xff, // ACL_MASK r--
		0x20, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, // ACL_OTHER ---
	}
	if err := syscall.Setxattr(tmp, "system.posix_acl_access", acl, 0); err != nil {
		t.Skipf("filesystem does not support POSIX ACLs: %v", err)
	}
	if err := matchConfigFileAccess(tmp, target); err == nil {
		t.Fatal("a temp file with an inherited ACL must not replace the config")
	}
}

func TestMatchConfigFileAccessRejectsDifferentSecurityLabel(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	tmp := filepath.Join(dir, "tmp")
	if err := os.WriteFile(target, []byte("a"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	// SELinux labels are not settable here without SELinux; a user xattr
	// stands in to exercise the comparison helper.
	if err := syscall.Setxattr(target, "user.cpa-test-label", []byte("config_t"), 0); err != nil {
		t.Skipf("filesystem does not support user xattrs: %v", err)
	}
	a, errA := readXattr(target, "user.cpa-test-label")
	b, errB := readXattr(tmp, "user.cpa-test-label")
	if errA != nil || errB != nil || a == b {
		t.Fatalf("labels %q/%q errors %v/%v, want differing labels", a, b, errA, errB)
	}
	if label, err := readXattr(tmp, "security.selinux"); err != nil {
		t.Fatalf("missing SELinux label must read as empty, got %q %v", label, err)
	}
}

func TestMatchConfigFileAccessRejectsNetworkFilesystem(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	tmp := filepath.Join(dir, "tmp")
	if err := os.WriteFile(target, []byte("a"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	prev := webTextStatfs
	t.Cleanup(func() { webTextStatfs = prev })
	webTextStatfs = func(_ string, buf *syscall.Statfs_t) error {
		buf.Type = 0x6969 // NFS
		return nil
	}
	if err := matchConfigFileAccess(tmp, target); err == nil {
		t.Fatal("a config on NFS must be rewritten in place, not replaced")
	}
}
