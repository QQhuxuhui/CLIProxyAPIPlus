package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPreserveSIWC(t *testing.T) {
	section := func(token string) map[string]any { return map[string]any{"access_token": token} }
	for _, tc := range []struct {
		name                 string
		disk, incoming, want map[string]any
	}{
		{"same account takes disk", map[string]any{"account_id": "a", "siwc": section("new"), "use_siwc": true},
			map[string]any{"account_id": "a", "siwc": section("old"), "use_siwc": false},
			map[string]any{"account_id": "a", "siwc": section("new"), "use_siwc": true}},
		{"absent on disk is removed", map[string]any{"account_id": "a"},
			map[string]any{"account_id": "a", "siwc": section("old"), "use_siwc": true}, map[string]any{"account_id": "a"}},
		{"other account inherits nothing", map[string]any{"account_id": "a", "siwc": section("new"), "use_siwc": true},
			map[string]any{"account_id": "b"}, map[string]any{"account_id": "b"}},
		{"unknown account inherits nothing", map[string]any{"siwc": section("new")}, map[string]any{}, map[string]any{}},
	} {
		PreserveSIWC(tc.disk, tc.incoming)
		if !reflect.DeepEqual(tc.incoming, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, tc.incoming, tc.want)
		}
	}

	// Uploads: an existing partition wins over a backup, a first import keeps its own.
	disk := map[string]any{"account_id": "a", "siwc": section("rotated"), "use_siwc": true}
	for _, uploaded := range []any{section("backup"), nil, map[string]any{}} {
		upload := map[string]any{"account_id": "a", "siwc": uploaded}
		if !PreserveUploadedSIWC(disk, upload) || !reflect.DeepEqual(upload["siwc"], section("rotated")) || upload["use_siwc"] != true {
			t.Errorf("upload with siwc=%v became %v", uploaded, upload)
		}
	}
	first := map[string]any{"account_id": "a", "siwc": section("imported")}
	if PreserveUploadedSIWC(map[string]any{"account_id": "a"}, first) || !reflect.DeepEqual(first["siwc"], section("imported")) {
		t.Errorf("first import became %v", first)
	}
}

func TestWriteJSONFileAtomicKeepsOldFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	if err := os.WriteFile(path, []byte(`{"old":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONFileAtomic(path, map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("expected an encoding error")
	}
	// Renaming over a non-empty directory fails after the temporary file was written.
	blocked := filepath.Join(dir, "blocked.json")
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONFileAtomic(blocked, map[string]any{}); err == nil {
		t.Fatal("expected a rename error")
	}
	if raw, _ := os.ReadFile(path); string(raw) != `{"old":true}` {
		t.Fatalf("old file = %s", raw)
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Errorf("temporary file %s was left behind", entry.Name())
		}
	}
	if err := WriteJSONFileAtomic(path, map[string]any{"new": true}); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm()&0o077 != 0 {
		t.Errorf("mode = %v", info.Mode())
	}
}

func TestAuthDirLockSerializesWriters(t *testing.T) {
	dir := t.TempDir()
	active, maxActive := 0, 0
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = WithAuthDirLock(dir, func(locked bool) error {
				if !locked {
					t.Error("inter-process lock not acquired")
				}
				active++
				maxActive = max(maxActive, active)
				active--
				return nil
			})
		}()
	}
	wg.Wait()
	if maxActive != 1 {
		t.Fatalf("%d writers were active at once", maxActive)
	}
	_ = WithAuthDirLock(filepath.Join(dir, "missing"), func(locked bool) error {
		if locked {
			t.Error("locked a directory that does not exist")
		}
		return nil
	})
}

func TestAcquireSIWCRefreshLockHonorsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.json")
	release, err := AcquireSIWCRefreshLock(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*siwcLockPollInterval)
	defer cancel()
	if _, errHeld := AcquireSIWCRefreshLock(ctx, path); !errors.Is(errHeld, context.DeadlineExceeded) {
		t.Fatalf("second holder: err = %v", errHeld)
	}
	release()
	again, errAgain := AcquireSIWCRefreshLock(context.Background(), path)
	if errAgain != nil {
		t.Fatal(errAgain)
	}
	again()
}

func TestCodexTokenStorageMergedDataSetsType(t *testing.T) {
	storage := (&CodexAuth{}).CreateTokenStorage(&CodexAuthBundle{TokenData: CodexTokenData{AccessToken: "a", AccountID: "acct"}, LastRefresh: time.Now().Format(time.RFC3339)})
	data, err := storage.MergedData()
	if err != nil || data["type"] != "codex" || data["account_id"] != "acct" {
		t.Fatalf("data = %v, err = %v", data, err)
	}
}
