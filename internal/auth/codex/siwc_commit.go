package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
)

// ErrSIWCTarget reports that a credential file cannot take the requested SIWC change: it is
// missing, not a Codex OAuth credential, or not the credential the operation started from.
var ErrSIWCTarget = errors.New("SIWC target credential is missing, changed or not eligible")

// SIWCCommit describes one change of the SIWC partition of a credential file.
type SIWCCommit struct {
	// AccountID is the account the file must hold.
	AccountID string
	// Check inspects the current file content under the write lock, before anything is written.
	Check func(disk map[string]any) error
	// Section returns the new "siwc" section, or nil to keep the current one.
	Section func(current map[string]any) map[string]any
	// Enable sets use_siwc. Nil keeps the value found in the file.
	Enable *bool
	// Publish runs after the successful write, still under the lock, with the new content.
	Publish func(updated map[string]any) error
}

// CommitSIWC applies commit to the credential file at path. Every other value of the file is kept
// byte for byte, and a failure leaves the file untouched.
func CommitSIWC(path string, commit SIWCCommit) error {
	return WithAuthDirLock(filepath.Dir(path), func(locked bool) error {
		if !locked {
			return fmt.Errorf("SIWC commit: cannot lock the credential directory")
		}
		info, errStat := os.Lstat(path)
		if errStat != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("SIWC commit: %w", ErrSIWCTarget)
		}
		raw, errRead := os.ReadFile(path)
		if errRead != nil {
			return fmt.Errorf("SIWC commit: read credential file: %w", errRead)
		}
		var fields map[string]json.RawMessage
		var disk map[string]any
		if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &disk) != nil || ValidateSIWCTarget(disk) != nil || CredentialAccountID(disk) != commit.AccountID {
			return fmt.Errorf("SIWC commit: %w", ErrSIWCTarget)
		}
		if commit.Check != nil {
			if errCheck := commit.Check(disk); errCheck != nil {
				return errCheck
			}
		}
		if commit.Section != nil {
			current, _ := disk[SIWCKey].(map[string]any)
			section, errEncode := json.Marshal(commit.Section(current))
			if errEncode != nil {
				return fmt.Errorf("SIWC commit: encode section: %w", errEncode)
			}
			fields[SIWCKey] = section
		}
		if commit.Enable != nil {
			fields[UseSIWCKey] = json.RawMessage(fmt.Sprint(*commit.Enable))
		}
		encoded, errEncode := json.Marshal(fields)
		if errEncode != nil {
			return fmt.Errorf("SIWC commit: encode credential file: %w", errEncode)
		}
		if errWrite := WriteFileAtomic(path, encoded); errWrite != nil {
			return fmt.Errorf("SIWC commit: %w", errWrite)
		}
		if commit.Publish == nil {
			return nil
		}
		// Decode what was written, so memory holds the same types as after a file reload.
		updated := make(map[string]any)
		if errDecode := json.Unmarshal(encoded, &updated); errDecode != nil {
			return fmt.Errorf("SIWC commit: decode credential file: %w", errDecode)
		}
		return commit.Publish(updated)
	})
}

// ValidateSIWCTarget checks that credential metadata is a Codex OAuth credential of a known
// account, which is what a SIWC partition can be attached to.
func ValidateSIWCTarget(metadata map[string]any) error {
	kind, _ := metadata["type"].(string)
	if !strings.EqualFold(strings.TrimSpace(kind), "codex") {
		return fmt.Errorf("credential type must be codex")
	}
	for _, key := range []string{"access_token", "refresh_token", "account_id"} {
		if value, _ := metadata[key].(string); strings.TrimSpace(value) == "" {
			return fmt.Errorf("codex credential requires a non-empty %s", key)
		}
	}
	return nil
}

// ResolveSIWCPath resolves a credential file inside authDir. Directory aliases are allowed, but
// the credential itself must be a regular file and not a symbolic link.
func ResolveSIWCPath(authDir, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("credential file path is empty")
	}
	dir, errDir := util.ResolveAuthDir(authDir)
	if errDir != nil {
		return "", fmt.Errorf("resolve auth directory: %w", errDir)
	}
	root, errRoot := realAbs(dir)
	if errRoot != nil {
		return "", fmt.Errorf("resolve auth directory: %w", errRoot)
	}
	info, errStat := os.Lstat(path)
	if errStat != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("credential must be an existing regular file")
	}
	resolved, errPath := realAbs(path)
	if errPath != nil {
		return "", fmt.Errorf("resolve credential file: %w", errPath)
	}
	relative, errRel := filepath.Rel(root, resolved)
	if errRel != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("credential file must belong to the auth directory")
	}
	return resolved, nil
}

func realAbs(path string) (string, error) {
	abs, errAbs := filepath.Abs(path)
	if errAbs != nil {
		return "", errAbs
	}
	return filepath.EvalSymlinks(abs)
}
