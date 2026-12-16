package auth

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	codexauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func siwcStoreRecord(path string, metadata map[string]any) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: filepath.Base(path), Provider: "codex", FileName: filepath.Base(path), Metadata: metadata,
		Attributes: map[string]string{cliproxyauth.AttributePath: path}}
}

func siwcStoreWrite(t *testing.T, path string, metadata map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(metadata)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func siwcStoreRead(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]any
	if err = json.Unmarshal(raw, &metadata); err != nil {
		t.Fatal(err)
	}
	return metadata
}

func TestFileStoreSIWCKeepsPartitionOfStaleSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.json")
	section := func(token string) map[string]any { return map[string]any{"refresh_token": token} }
	siwcStoreWrite(t, path, map[string]any{"type": "codex", "account_id": "acct", "access_token": "old", "use_siwc": true, "siwc": section("new")})
	_, err := NewFileTokenStore().Save(context.Background(), siwcStoreRecord(path, map[string]any{
		"type": "codex", "account_id": "acct", "access_token": "refreshed", "use_siwc": false, "siwc": section("stale")}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"type": "codex", "account_id": "acct", "access_token": "refreshed", "disabled": false, "use_siwc": true, "siwc": section("new")}
	if got := siwcStoreRead(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("file = %v, want %v", got, want)
	}
}

func TestFileStoreSIWCDropsSavesOfGoneCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.json")
	snapshot := func() *cliproxyauth.Auth {
		return siwcStoreRecord(path, map[string]any{"type": "codex", "account_id": "acct-1", "siwc": map[string]any{"refresh_token": "r"}})
	}
	store := NewFileTokenStore()
	if saved, err := store.Save(context.Background(), snapshot()); err != nil || saved != "" {
		t.Errorf("deleted file: saved = %q, err = %v", saved, err)
	}
	if _, errStat := os.Stat(path); !os.IsNotExist(errStat) {
		t.Fatal("a late save created the deleted file again")
	}
	siwcStoreWrite(t, path, map[string]any{"type": "codex", "account_id": "acct-2"})
	if _, err := store.Save(context.Background(), snapshot()); err != nil {
		t.Fatal(err)
	}
	if got := siwcStoreRead(t, path); got["account_id"] != "acct-2" || codexauth.HasSIWC(got) {
		t.Fatalf("a late save replaced another account: %v", got)
	}
}

func TestFileStoreSIWCLoginSavesStorage(t *testing.T) {
	for _, tc := range []struct {
		account string
		keeps   bool
	}{{"acct-1", true}, {"acct-2", false}, {"", false}} {
		path := filepath.Join(t.TempDir(), "a.json")
		siwcStoreWrite(t, path, map[string]any{"type": "codex", "account_id": "acct-1", "access_token": "old", "use_siwc": true, "siwc": map[string]any{"refresh_token": "r"}})
		record := siwcStoreRecord(path, map[string]any{"email": "e"})
		record.Storage = (&codexauth.CodexAuth{}).CreateTokenStorage(&codexauth.CodexAuthBundle{TokenData: codexauth.CodexTokenData{AccessToken: "new", RefreshToken: "nr", AccountID: tc.account}})
		cliproxyauth.MergeExistingAuthMetadata(record, siwcStoreRead(t, path))
		if _, err := NewFileTokenStore().Save(cliproxyauth.WithAuthCreationIntent(context.Background()), record); err != nil {
			t.Fatal(err)
		}
		got := siwcStoreRead(t, path)
		if got["type"] != "codex" || got["access_token"] != "new" || got["account_id"] != tc.account || codexauth.HasSIWC(got) != tc.keeps {
			t.Errorf("%s: file = %v", tc.account, got)
		}
	}
}

// Credentials without SIWC are written exactly as before: in place, with the same bytes.
func TestFileStoreSIWCLeavesOtherCredentialsAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.json")
	siwcStoreWrite(t, path, map[string]any{"type": "codex", "account_id": "acct-1"})
	before, _ := os.Stat(path)
	metadata := map[string]any{"type": "codex", "account_id": "acct-2", "access_token": "a"}
	if _, err := NewFileTokenStore().Save(context.Background(), siwcStoreRecord(path, metadata)); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	raw, _ := os.ReadFile(path)
	want, _ := json.Marshal(metadata)
	if !os.SameFile(before, after) || string(raw) != string(want) {
		t.Errorf("same file = %v, content = %s, want %s", os.SameFile(before, after), raw, want)
	}
	// A missing file is still created.
	other := filepath.Join(t.TempDir(), "b.json")
	if _, err := NewFileTokenStore().Save(context.Background(), siwcStoreRecord(other, map[string]any{"type": "codex"})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Error(err)
	}
}

func TestFileStoreSIWCUnreadableFileIsNotReplaced(t *testing.T) {
	// A directory in place of the file fails to read for every user, root included.
	path := filepath.Join(t.TempDir(), "a.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	record := siwcStoreRecord(path, map[string]any{"type": "codex", "account_id": "acct-1"})
	if _, err := NewFileTokenStore().Save(cliproxyauth.WithAuthCreationIntent(context.Background()), record); err == nil {
		t.Error("the save ignored a read error")
	}
	if _, err := codexauth.WriteUploadedCredential(path, []byte(`{"type":"codex"}`)); err == nil {
		t.Error("the upload ignored a read error")
	}
}

func TestUploadSIWCRepairsDamagedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.json")
	if err := os.WriteFile(path, []byte(`{"siwc":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := codexauth.WriteUploadedCredential(path, []byte(`{"type":"codex","account_id":"acct-1"}`)); err != nil {
		t.Fatal(err)
	}
	if got := siwcStoreRead(t, path); got["account_id"] != "acct-1" {
		t.Errorf("file = %v", got)
	}
}
