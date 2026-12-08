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
	if os.Geteuid() == 0 && mi.Mode().Perm() != 0o640 {
		t.Fatalf("perm = %v, want 0640", mi.Mode().Perm())
	}
}
