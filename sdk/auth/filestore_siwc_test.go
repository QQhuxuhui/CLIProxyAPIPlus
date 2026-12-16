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
	for _, replacement := range []map[string]any{{"type": "codex", "account_id": "acct-2"}, {"type": "codex", "access_token": "no-account"}} {
		siwcStoreWrite(t, path, replacement)
		if _, err := store.Save(context.Background(), snapshot()); err != nil {
			t.Fatal(err)
		}
		if got := siwcStoreRead(t, path); !reflect.DeepEqual(got, replacement) {
			t.Errorf("a late save replaced another credential: %v", got)
		}
	}
	// A bound credential that learns its account from a refresh is still saved.
	siwcStoreWrite(t, path, map[string]any{"type": "codex", "siwc": map[string]any{"refresh_token": "r"}})
	if _, err := store.Save(context.Background(), snapshot()); err != nil {
		t.Fatal(err)
	}
	if got := siwcStoreRead(t, path); got["account_id"] != "acct-1" {
		t.Errorf("the learned account was not saved: %v", got)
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

// interleavedStore changes the file after the manager checked it and before the save gets the lock.
type interleavedStore struct {
	*FileTokenStore
	before func()
}

func (s *interleavedStore) Save(ctx context.Context, auth *cliproxyauth.Auth) (string, error) {
	if s.before != nil {
		s.before()
	}
	return s.FileTokenStore.Save(ctx, auth)
}

func TestFileStoreSIWCAccountChangingRefreshChecksFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, path string)
		want   string
	}{
		{"file unchanged", nil, "acct-2"},
		{"file deleted", func(t *testing.T, path string) { _ = os.Remove(path) }, ""},
		{"third account uploaded", func(t *testing.T, path string) {
			siwcStoreWrite(t, path, map[string]any{"type": "codex", "account_id": "acct-3", "siwc": map[string]any{"refresh_token": "r3"}})
		}, "acct-3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a.json")
			siwcStoreWrite(t, path, map[string]any{"type": "codex", "account_id": "acct-1", "access_token": "a", "refresh_token": "r", "use_siwc": true, "siwc": map[string]any{"refresh_token": "r1"}})
			store := &interleavedStore{FileTokenStore: NewFileTokenStore()}
			manager := cliproxyauth.NewManager(store, nil, nil)
			base, err := manager.Register(cliproxyauth.WithSkipPersist(context.Background()), siwcStoreRecord(path, siwcStoreRead(t, path)))
			if err != nil {
				t.Fatal(err)
			}
			if tc.before != nil {
				store.before = func() { tc.before(t, path) }
			}
			refreshed := base.Clone()
			refreshed.Metadata["account_id"], refreshed.Metadata["access_token"] = "acct-2", "a2"
			if _, err = manager.UpdateRefreshedAuth(context.Background(), base, refreshed); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if _, errStat := os.Stat(path); !os.IsNotExist(errStat) {
					t.Fatal("the deleted file was created again")
				}
				return
			}
			if got := siwcStoreRead(t, path); got["account_id"] != tc.want || codexauth.HasSIWC(got) != (tc.want == "acct-3") {
				t.Errorf("file = %v", got)
			}
		})
	}
}

// Another save of the same credential may overtake the save of a refresh that changed the account.
func TestFileStoreSIWCAccountChangingRefreshSurvivesOtherSaves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.json")
	siwcStoreWrite(t, path, map[string]any{"type": "codex", "account_id": "acct-1", "access_token": "a", "refresh_token": "r", "use_siwc": true, "siwc": map[string]any{"refresh_token": "r1"}})
	manager := cliproxyauth.NewManager(nil, nil, nil)
	base, err := manager.Register(context.Background(), siwcStoreRecord(path, siwcStoreRead(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	refreshed := base.Clone()
	refreshed.Metadata["account_id"], refreshed.Metadata["access_token"] = "acct-2", "a2"
	// The refresh is published, but its own save never happens.
	if _, err = manager.UpdateRefreshedAuth(cliproxyauth.WithSkipPersist(context.Background()), base, refreshed); err != nil {
		t.Fatal(err)
	}
	manager.SetStore(NewFileTokenStore())
	for _, note := range []string{"first", "second"} {
		current, _ := manager.GetByID(base.ID)
		current.Metadata["note"] = note
		if _, err = manager.Update(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if got := siwcStoreRead(t, path); got["account_id"] != "acct-2" || got["access_token"] != "a2" || got["note"] != note || codexauth.HasSIWC(got) {
			t.Errorf("%s: file = %v", note, got)
		}
	}
}

// Once the account change is saved, a late save of that account cannot replace an upload that
// brings the former account back.
func TestFileStoreSIWCAccountReplacementIsHonouredOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.json")
	former := map[string]any{"type": "codex", "account_id": "acct-1", "access_token": "a", "refresh_token": "r", "use_siwc": true, "siwc": map[string]any{"refresh_token": "r1"}}
	siwcStoreWrite(t, path, former)
	manager := cliproxyauth.NewManager(NewFileTokenStore(), nil, nil)
	base, err := manager.Register(cliproxyauth.WithSkipPersist(context.Background()), siwcStoreRecord(path, siwcStoreRead(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	change := func() {
		t.Helper()
		current, _ := manager.GetByID(base.ID)
		refreshed := current.Clone()
		refreshed.Metadata["account_id"], refreshed.Metadata["access_token"] = "acct-2", "a2"
		if _, err = manager.UpdateRefreshedAuth(context.Background(), current, refreshed); err != nil {
			t.Fatal(err)
		}
		if got := siwcStoreRead(t, path); got["account_id"] != "acct-2" {
			t.Fatalf("the account change was not saved: %v", got)
		}
	}
	change()

	// The upload wrote the file but has not reached the manager when the late save arrives.
	siwcStoreWrite(t, path, former)
	manager.MarkResult(context.Background(), cliproxyauth.Result{AuthID: base.ID, Provider: "codex", Model: "gpt-6", Success: true})
	if got := siwcStoreRead(t, path); !reflect.DeepEqual(got, former) {
		t.Fatalf("a late save replaced the upload: %v", got)
	}

	// A new refresh of the uploaded credential may change the account again.
	uploaded, _ := manager.GetByID(base.ID)
	uploaded.Metadata = siwcStoreRead(t, path)
	if _, err = manager.Update(cliproxyauth.WithSkipPersist(context.Background()), uploaded); err != nil {
		t.Fatal(err)
	}
	change()
}
