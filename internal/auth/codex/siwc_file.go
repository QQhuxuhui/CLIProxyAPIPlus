package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Keys of a credential file that belong to the SIWC partition.
const (
	SIWCKey    = "siwc"
	UseSIWCKey = "use_siwc"
)

const (
	siwcDirLockName      = ".codex-siwc.lock"
	siwcLockPollInterval = 50 * time.Millisecond
)

// errSIWCLockHeld reports that another process holds a non-blocking lock.
var errSIWCLockHeld = errors.New("lock is held by another process")

var siwcDirMutexes sync.Map

func canonicalLockPath(path string) string {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if abs, errAbs := filepath.Abs(cleaned); errAbs == nil {
		cleaned = abs
	}
	if real, errReal := filepath.EvalSymlinks(cleaned); errReal == nil {
		cleaned = real
	}
	return cleaned
}

// WithAuthDirLock runs fn while holding the credential write lock of dir. The lock covers every
// process that writes credential files of that directory. It is held only for local file work,
// never across network calls, and it is not reentrant.
//
// locked tells fn whether the inter-process part was acquired. Without it, callers must refuse
// to write SIWC data, while other writes may proceed as they did before this lock existed.
func WithAuthDirLock(dir string, fn func(locked bool) error) error {
	dir = canonicalLockPath(dir)
	value, _ := siwcDirMutexes.LoadOrStore(dir, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	release, errLock := acquireFileLock(filepath.Join(dir, siwcDirLockName), true)
	if errLock != nil {
		return fn(false)
	}
	defer release()
	return fn(true)
}

// AcquireSIWCRefreshLock takes the inter-process refresh lock of one credential file. It is held
// over re-read, token exchange and commit, so two processes never send the same refresh token.
func AcquireSIWCRefreshLock(ctx context.Context, authFilePath string) (func(), error) {
	path := canonicalLockPath(authFilePath)
	sum := sha256.Sum256([]byte(filepath.Base(path)))
	lockPath := filepath.Join(filepath.Dir(path), ".codex-siwc-"+hex.EncodeToString(sum[:8])+".lock")
	for {
		release, errLock := acquireFileLock(lockPath, false)
		if errLock == nil {
			return release, nil
		}
		if !errors.Is(errLock, errSIWCLockHeld) {
			return nil, fmt.Errorf("acquire SIWC refresh lock: %w", errLock)
		}
		timer := time.NewTimer(siwcLockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// WriteFileAtomic replaces path with data through a temporary file in the same directory. The
// previous file stays untouched when any step fails.
func WriteFileAtomic(path string, data []byte) (err error) {
	tmp, errTmp := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if errTmp != nil {
		return fmt.Errorf("create temporary credential file: %w", errTmp)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if errChmod := tmp.Chmod(0o600); errChmod != nil {
		return fmt.Errorf("chmod temporary credential file: %w", errChmod)
	}
	if _, errWrite := tmp.Write(data); errWrite != nil {
		return fmt.Errorf("write temporary credential file: %w", errWrite)
	}
	if errSync := tmp.Sync(); errSync != nil {
		return fmt.Errorf("sync temporary credential file: %w", errSync)
	}
	if errClose := tmp.Close(); errClose != nil {
		return fmt.Errorf("close temporary credential file: %w", errClose)
	}
	if errRename := os.Rename(tmpPath, path); errRename != nil {
		return fmt.Errorf("replace credential file: %w", errRename)
	}
	return nil
}

// WriteJSONFileAtomic encodes data and replaces path with it.
func WriteJSONFileAtomic(path string, data any) error {
	raw, errMarshal := json.Marshal(data)
	if errMarshal != nil {
		return fmt.Errorf("encode credential file: %w", errMarshal)
	}
	return WriteFileAtomic(path, raw)
}

// HasSIWC reports whether credential metadata contains any SIWC key.
func HasSIWC(metadata map[string]any) bool {
	if _, ok := metadata[SIWCKey]; ok {
		return true
	}
	_, ok := metadata[UseSIWCKey]
	return ok
}

// CredentialAccountID returns the account_id of credential metadata.
func CredentialAccountID(metadata map[string]any) string {
	accountID, _ := metadata["account_id"].(string)
	return strings.TrimSpace(accountID)
}

// SameAccount reports whether both metadata maps name the same non-empty account.
func SameAccount(a, b map[string]any) bool {
	accountID := CredentialAccountID(a)
	return accountID != "" && accountID == CredentialAccountID(b)
}

// DifferentAccounts reports whether both metadata maps name an account and the accounts differ.
func DifferentAccounts(a, b map[string]any) bool {
	left, right := CredentialAccountID(a), CredentialAccountID(b)
	return left != "" && right != "" && left != right
}

// CredentialReplaced reports whether current no longer holds the credential snapshot was taken
// from. An account ID that appeared or vanished also counts, except on a bound credential that
// learns its account from a refresh. Callers use it only where SIWC is involved.
func CredentialReplaced(current, snapshot map[string]any) bool {
	now, then := CredentialAccountID(current), CredentialAccountID(snapshot)
	if now == then {
		return false
	}
	return now != "" || !HasSIWC(current)
}

// PreserveSIWC sets the SIWC keys of incoming from disk when both belong to the same account,
// because only the dedicated bind, refresh and toggle operations may change them. Keys absent on
// disk are removed. A different or unknown account keeps its own keys and inherits nothing.
func PreserveSIWC(disk, incoming map[string]any) {
	if incoming == nil || !SameAccount(disk, incoming) {
		return
	}
	copySIWCKeys(incoming, disk)
}

// PreserveUploadedSIWC is PreserveSIWC for an uploaded file: a partition on disk wins over the
// upload, which may be an old backup, while a first import may bring its own partition.
func PreserveUploadedSIWC(disk, incoming map[string]any) bool {
	if incoming == nil || !SameAccount(disk, incoming) {
		return false
	}
	if section, ok := disk[SIWCKey].(map[string]any); !ok || len(section) == 0 {
		return false
	}
	copySIWCKeys(incoming, disk)
	return true
}

func copySIWCKeys(dst, src map[string]any) {
	for _, key := range []string{SIWCKey, UseSIWCKey} {
		if value, ok := src[key]; ok {
			dst[key] = value
		} else {
			delete(dst, key)
		}
	}
}

// ReadCredentialMap reads a credential file as a JSON object. Numbers keep their exact text.
func ReadCredentialMap(path string) (map[string]any, error) {
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		return nil, errRead
	}
	return DecodeCredentialMap(raw)
}

// DecodeCredentialMap decodes a credential file. Numbers keep their exact text.
func DecodeCredentialMap(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var metadata map[string]any
	if errDecode := decoder.Decode(&metadata); errDecode != nil || metadata == nil {
		return nil, fmt.Errorf("invalid credential JSON")
	}
	return metadata, nil
}

// WriteUploadedCredential stores an uploaded credential file and returns the content written. An
// upload for the account already stored at path keeps the SIWC partition on disk, because the
// upload may be an older backup. Content without SIWC on either side is written as given.
func WriteUploadedCredential(path string, data []byte) ([]byte, error) {
	final := data
	errWrite := WithAuthDirLock(filepath.Dir(path), func(locked bool) error {
		var disk map[string]any
		if current, errRead := os.ReadFile(path); errRead == nil {
			// A damaged file has no partition to keep; uploading is how it gets repaired.
			disk, _ = DecodeCredentialMap(current)
		} else if !os.IsNotExist(errRead) {
			return fmt.Errorf("read existing credential file: %w", errRead)
		}
		incoming, errIncoming := DecodeCredentialMap(data)
		if errIncoming != nil || (!HasSIWC(disk) && !HasSIWC(incoming)) {
			return os.WriteFile(path, data, 0o600)
		}
		if !locked {
			return fmt.Errorf("cannot lock the credential directory")
		}
		kind, _ := incoming["type"].(string)
		if strings.EqualFold(strings.TrimSpace(kind), "codex") && PreserveUploadedSIWC(disk, incoming) {
			merged, errEncode := json.Marshal(incoming)
			if errEncode != nil {
				return fmt.Errorf("encode credential file: %w", errEncode)
			}
			final = merged
		}
		return WriteFileAtomic(path, final)
	})
	if errWrite != nil {
		return nil, errWrite
	}
	return final, nil
}

// RemoveCredentialFile deletes a credential file under the write lock, so that a SIWC commit in
// progress cannot create it again.
func RemoveCredentialFile(path string) error {
	return WithAuthDirLock(filepath.Dir(path), func(bool) error { return os.Remove(path) })
}
