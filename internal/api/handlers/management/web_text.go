package management

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	log "github.com/sirupsen/logrus"
)

// webTextSnapshot is the snapshot source; tests replace it.
var webTextSnapshot = func() any { return webtext.Snapshot() }

// Package hooks for the web-text management routes; tests replace them.
var (
	webTextCurrentControl   = webtext.CurrentControl
	webTextRestoreCandidate = webtext.RestoreCandidate
	webTextBootID           = webtext.BootID
	// webTextRename replaces the config file with the written temp file.
	webTextRename = os.Rename
	// webTextTempWrite writes the temp config file body; tests replace it.
	webTextTempWrite = func(f *os.File, data []byte) (int, error) { return f.Write(data) }
	// webTextCreateTemp creates the temp config file; tests replace it.
	webTextCreateTemp = os.CreateTemp
	// webTextMatchAccess gives the temp file the target's owner and group.
	webTextMatchAccess = matchConfigFileAccess
	// webTextReplaceByRename selects the temp file + rename write path. Only
	// Linux can verify that the temp file's owner, group and ACL match the
	// config; other platforms rewrite the config file in place.
	webTextReplaceByRename = runtime.GOOS == "linux"
)

// GetWebTextModels reports the web text line state: activation, hidden-model
// discovery, per-alias candidate availability and counters. It is read-only.
func (h *Handler) GetWebTextModels(c *gin.Context) {
	c.JSON(http.StatusOK, webTextSnapshot())
}

// readConfigFileLocked reads the config file; a missing file reads as empty.
// Callers must hold h.mu.
func (h *Handler) readConfigFileLocked() ([]byte, error) {
	data, errRead := os.ReadFile(h.configFilePath)
	if errRead != nil {
		if os.IsNotExist(errRead) {
			return nil, nil
		}
		return nil, errRead
	}
	return data, nil
}

// GetWebTextConfig returns the web-text block of the config file on disk
// (normalized, defaults filled) and its etag.
func (h *Handler) GetWebTextConfig(c *gin.Context) {
	h.mu.Lock()
	data, errRead := h.readConfigFileLocked()
	h.mu.Unlock()
	if errRead != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read config file: %v", errRead)})
		return
	}
	wt, errParse := config.ParseWebTextSubtree(data)
	if errParse != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": errParse.Error()})
		return
	}
	etag := config.WebTextConfigETag(wt)
	c.Header("ETag", `"`+etag+`"`)
	c.JSON(http.StatusOK, gin.H{"config": json.RawMessage(config.WebTextConfigJSON(wt)), "etag": etag})
}

// webTextConfigRequest is the PUT body; enabled and models must be present.
type webTextConfigRequest struct {
	Enabled                  *bool                  `json:"enabled"`
	ErrorStatus              int                    `json:"error-status"`
	DiscoveryInterval        string                 `json:"discovery-interval"`
	MaxConcurrencyPerAccount int                    `json:"max-concurrency-per-account"`
	Models                   *[]config.WebTextModel `json:"models"`
}

func webTextBadRequest(c *gin.Context, message string, problems []string) {
	if problems == nil {
		problems = []string{}
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": message, "problems": problems})
}

// decodeWebTextConfigRequest decodes exactly one JSON object with known fields.
func decodeWebTextConfigRequest(body io.Reader) (config.WebTextConfig, error) {
	var req webTextConfigRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if errDecode := dec.Decode(&req); errDecode != nil {
		return config.WebTextConfig{}, errDecode
	}
	if _, errExtra := dec.Token(); !errors.Is(errExtra, io.EOF) {
		return config.WebTextConfig{}, errors.New("body must contain a single JSON object")
	}
	if req.Enabled == nil {
		return config.WebTextConfig{}, errors.New("enabled is required")
	}
	if req.Models == nil {
		return config.WebTextConfig{}, errors.New("models is required (use [] to clear)")
	}
	return config.WebTextConfig{
		Enabled:                  *req.Enabled,
		ErrorStatus:              req.ErrorStatus,
		DiscoveryInterval:        req.DiscoveryInterval,
		MaxConcurrencyPerAccount: req.MaxConcurrencyPerAccount,
		Models:                   *req.Models,
	}, nil
}

// parseIfMatch returns the etag of an If-Match header (quotes and weak prefix
// removed) and whether the header was present.
func parseIfMatch(header string) (string, bool) {
	value := strings.TrimSpace(header)
	if value == "" {
		return "", false
	}
	value = strings.TrimPrefix(value, "W/")
	return strings.Trim(value, `"`), true
}

// PutWebTextConfig replaces the web-text block of the config file. The disk
// file is the source of truth: the etag check, the candidate file and all
// validation use one read made under h.mu.
func (h *Handler) PutWebTextConfig(c *gin.Context) {
	ifMatch, hasIfMatch := parseIfMatch(c.GetHeader("If-Match"))
	if !hasIfMatch {
		c.JSON(http.StatusPreconditionRequired, gin.H{"error": "If-Match is required"})
		return
	}
	submitted, errDecode := decodeWebTextConfigRequest(c.Request.Body)
	if errDecode != nil {
		webTextBadRequest(c, "invalid request body", []string{errDecode.Error()})
		return
	}
	normalized := submitted
	normalized.Models = append([]config.WebTextModel(nil), submitted.Models...)
	if warnings := normalized.Normalize(); len(warnings) > 0 {
		webTextBadRequest(c, "invalid web-text config", warnings)
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	data, errRead := h.readConfigFileLocked()
	if errRead != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to read config file: %v", errRead)})
		return
	}
	current, errParse := config.ParseWebTextSubtree(data)
	if errParse != nil {
		webTextBadRequest(c, "config file is invalid", []string{errParse.Error()})
		return
	}
	if currentETag := config.WebTextConfigETag(current); currentETag != ifMatch {
		c.JSON(http.StatusPreconditionFailed, gin.H{"error": "web-text config was changed", "etag": currentETag})
		return
	}
	candidate, errReplace := config.ReplaceWebTextSubtree(data, normalized)
	if errReplace != nil {
		webTextBadRequest(c, "config file is invalid", []string{errReplace.Error()})
		return
	}
	next, errLoad := config.LoadConfigBytes(candidate)
	if errLoad != nil {
		webTextBadRequest(c, "config file is invalid", []string{errLoad.Error()})
		return
	}
	control := webTextCurrentControl()
	if control == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "web-text validation is unavailable"})
		return
	}
	if dropped := control.ValidateAliases(next); len(dropped) > 0 {
		aliases := make([]string, 0, len(dropped))
		for alias := range dropped {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		problems := make([]string, 0, len(aliases))
		for _, alias := range aliases {
			problems = append(problems, fmt.Sprintf("alias %s: %s", alias, dropped[alias]))
		}
		webTextBadRequest(c, "web-text aliases conflict", problems)
		return
	}

	inactiveReason := ""
	if active, reason := config.WebTextActive(next); !active && next.WebText.Enabled {
		inactiveReason = reason
	}
	// Only the web-text block of the in-memory config changes, copy-on-write:
	// the current object may be shared with a running config apply, so it is
	// never mutated. The copy is taken under h.mu, after any edit another
	// handler made to h.cfg before waiting for h.mu, so that edit is kept;
	// external edits of other blocks arrive with the file watcher reload.
	var target *config.Config
	if h.cfg != nil {
		target = h.cfg.CloneForRuntime()
		target.WebText = next.WebText
	} else {
		target = next
	}
	extra := gin.H{"etag": config.WebTextConfigETag(next.WebText), "inactive_reason": inactiveReason}
	h.persistConfigLockedWith(c, target, extra, func() error {
		return writeConfigFileAtomic(h.configFilePath, candidate)
	})
}

// writeConfigFileAtomic replaces path with data: a temp file in the same
// directory is written, synced and renamed over path. When the temp file or
// the rename fails (for example a single-file bind mount returning EBUSY or
// EXDEV), it falls back to rewriting path in place with the full bytes.
func writeConfigFileAtomic(path string, data []byte) error {
	target := path
	if resolved, errResolve := filepath.EvalSymlinks(path); errResolve == nil {
		target = resolved
	}
	perm := os.FileMode(0o644)
	if info, errStat := os.Stat(target); errStat == nil {
		perm = info.Mode().Perm()
	}
	if !webTextReplaceByRename {
		// No temp copy at all: on this platform a new file could get wider
		// access (inherited DACL) than the config, even briefly.
		if errWrite := writeConfigFileInPlace(target, data, perm); errWrite != nil {
			return fmt.Errorf("write failed, the config file may be incomplete: %w", errWrite)
		}
		return nil
	}
	tmpName, created, errTemp := writeTempConfigFile(filepath.Dir(target), data, func(name string) error {
		// Checked on the still empty 0600 temp file, before any config byte
		// is written: owner, group, ACL and SELinux label must match the
		// target, otherwise the copy could be readable by more principals.
		return webTextMatchAccess(name, target)
	})
	var accessErr *configAccessError
	if errors.As(errTemp, &accessErr) {
		log.WithError(accessErr.err).Warn("management: cannot keep config file owner/ACL/label on replace; rewriting the config file in place")
		if errWrite := writeConfigFileInPlace(target, data, perm); errWrite != nil {
			return fmt.Errorf("write failed, the config file may be incomplete: %w", errWrite)
		}
		return nil
	}
	if errTemp == nil {
		if errChmod := os.Chmod(tmpName, perm); errChmod != nil {
			if errRemove := os.Remove(tmpName); errRemove != nil && !os.IsNotExist(errRemove) {
				log.WithError(errRemove).Warn("management: failed to remove temporary config file")
			}
			return fmt.Errorf("set temporary config file permissions: %w", errChmod)
		}
		errRename := webTextRename(tmpName, target)
		if errRename == nil {
			syncDir(filepath.Dir(target))
			return nil
		}
		if errRemove := os.Remove(tmpName); errRemove != nil && !os.IsNotExist(errRemove) {
			log.WithError(errRemove).Warn("management: failed to remove temporary config file")
		}
		log.WithError(errRename).Warn("management: config rename failed; rewriting the config file in place")
	} else if created {
		// The temp file could be created but not fully written (for example
		// ENOSPC): an in-place rewrite would likely fail the same way after
		// truncating the original, so keep the original untouched.
		return fmt.Errorf("write temporary config file: %w", errTemp)
	} else if errors.Is(errTemp, fs.ErrPermission) || errors.Is(errTemp, syscall.EROFS) {
		// The directory refuses new files (read-only directory around a
		// writable file); rewriting the file itself is the only way to save.
		log.WithError(errTemp).Warn("management: temporary config file could not be created; rewriting the config file in place")
	} else {
		// Out of space, quota and similar errors would hit the in-place write
		// too, after it truncated the original: keep the original.
		return fmt.Errorf("create temporary config file: %w", errTemp)
	}
	if errWrite := writeConfigFileInPlace(target, data, perm); errWrite != nil {
		return fmt.Errorf("write failed, the config file may be incomplete: %w", errWrite)
	}
	return nil
}

// configAccessError reports that a new file in the config directory cannot
// get the config file's access control; nothing was written to it.
type configAccessError struct{ err error }

func (e *configAccessError) Error() string { return e.err.Error() }
func (e *configAccessError) Unwrap() error { return e.err }

// writeTempConfigFile creates an empty temp file in dir, runs check on it and
// only then writes data. A check failure removes the empty file and returns a
// *configAccessError.
func writeTempConfigFile(dir string, data []byte, check func(name string) error) (name string, created bool, err error) {
	tmp, errCreate := webTextCreateTemp(dir, ".config-web-text-*.tmp")
	if errCreate != nil {
		return "", false, errCreate
	}
	name = tmp.Name()
	fail := func(err error) (string, bool, error) {
		_ = tmp.Close()
		_ = os.Remove(name)
		return "", true, err
	}
	if check != nil {
		if errCheck := check(name); errCheck != nil {
			return fail(&configAccessError{err: errCheck})
		}
	}
	if _, errWrite := webTextTempWrite(tmp, data); errWrite != nil {
		return fail(errWrite)
	}
	if errSync := tmp.Sync(); errSync != nil {
		return fail(errSync)
	}
	if errClose := tmp.Close(); errClose != nil {
		_ = os.Remove(name)
		return "", true, errClose
	}
	return name, true, nil
}

func writeConfigFileInPlace(path string, data []byte, perm os.FileMode) error {
	f, errOpen := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if errOpen != nil {
		return errOpen
	}
	if _, errWrite := io.Copy(f, bytes.NewReader(data)); errWrite != nil {
		_ = f.Close()
		return errWrite
	}
	if errSync := f.Sync(); errSync != nil {
		_ = f.Close()
		return errSync
	}
	return f.Close()
}

// syncDir best-effort syncs a directory so a rename is durable.
func syncDir(dir string) {
	d, errOpen := os.Open(dir)
	if errOpen != nil {
		return
	}
	if errSync := d.Sync(); errSync != nil {
		log.WithError(errSync).Debug("management: config directory sync failed")
	}
	if errClose := d.Close(); errClose != nil {
		log.WithError(errClose).Debug("management: config directory close failed")
	}
}

// PostWebTextDiscovery queues a manual hidden-model discovery round.
func (h *Handler) PostWebTextDiscovery(c *gin.Context) {
	control := webTextCurrentControl()
	if control == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "web-text discovery loop is not running"})
		return
	}
	round, ok := control.TriggerDiscovery()
	if !ok {
		c.JSON(http.StatusConflict, gin.H{"error": "web-text discovery loop is not running"})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"round": round, "boot_id": webTextBootID()})
}

// PostWebTextCandidateRestore re-enables a disabled concrete candidate.
func (h *Handler) PostWebTextCandidateRestore(c *gin.Context) {
	var body struct {
		Alias string `json:"alias"`
		Model string `json:"model"`
	}
	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()
	if errDecode := dec.Decode(&body); errDecode != nil {
		webTextBadRequest(c, "invalid request body", []string{errDecode.Error()})
		return
	}
	if strings.TrimSpace(body.Alias) == "" || strings.TrimSpace(body.Model) == "" {
		webTextBadRequest(c, "invalid request body", []string{"alias and model are required"})
		return
	}
	if errRestore := webTextRestoreCandidate(body.Alias, body.Model); errRestore != nil {
		if errors.Is(errRestore, webtext.ErrAliasNotFound) || errors.Is(errRestore, webtext.ErrCandidateNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": errRestore.Error(), "code": "candidate_not_found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": errRestore.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}
