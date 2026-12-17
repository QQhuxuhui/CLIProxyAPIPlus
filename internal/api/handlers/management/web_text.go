package management

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
)

// webTextSnapshot is the snapshot source; tests replace it.
var webTextSnapshot = func() any { return webtext.Snapshot() }

// Package hooks for the web-text management routes; tests replace them.
var (
	webTextCurrentControl   = webtext.CurrentControl
	webTextRestoreCandidate = webtext.RestoreCandidate
	webTextBootID           = webtext.BootID
	// webTextWriteConfig writes the config file; tests replace it.
	webTextWriteConfig = writeConfigFile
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
	MessagesPerHour          optionalInt            `json:"messages-per-hour"`
	MaxImages                optionalInt            `json:"max-images"`
	ZipMaxImages             optionalInt            `json:"zip-max-images"`
	ZipMaxSizeMB             optionalInt            `json:"zip-max-size-mb"`
	Models                   *[]webTextModelRequest `json:"models"`
}

// webTextModelRequest is one models[] entry of the PUT body. It decodes as a
// config.WebTextModel (unknown fields rejected) and records whether the
// entry carried tool-protocol: an older client omits it, and the alias then
// keeps the value on disk.
type webTextModelRequest struct {
	config.WebTextModel
	hasToolProtocol bool
	// hasCodexShape: the entry carried codex-shape (an older client omits
	// it, and the alias then keeps the block on disk).
	hasCodexShape bool
	// hasParallelToolCalls: the entry carried parallel-tool-calls (an older
	// client omits it, and the alias then keeps the value on disk).
	hasParallelToolCalls bool
}

func (m *webTextModelRequest) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var model config.WebTextModel
	if errDecode := dec.Decode(&model); errDecode != nil {
		return errDecode
	}
	var fields map[string]json.RawMessage
	if errDecode := json.Unmarshal(data, &fields); errDecode != nil {
		return errDecode
	}
	m.WebTextModel = model
	m.hasToolProtocol = false
	m.hasCodexShape = false
	m.hasParallelToolCalls = false
	for key := range fields {
		// encoding/json matches field names case-insensitively.
		if strings.EqualFold(key, "tool-protocol") {
			m.hasToolProtocol = true
		}
		if strings.EqualFold(key, "codex-shape") {
			m.hasCodexShape = true
		}
		if strings.EqualFold(key, "parallel-tool-calls") {
			m.hasParallelToolCalls = true
		}
	}
	return nil
}

// optionalInt distinguishes an omitted JSON field (set=false), an explicit
// null (set=true, value=nil) and a number.
type optionalInt struct {
	set   bool
	value *int
}

func (o *optionalInt) UnmarshalJSON(data []byte) error {
	o.set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		o.value = nil
		return nil
	}
	var value int
	if errDecode := json.Unmarshal(data, &value); errDecode != nil {
		return errDecode
	}
	o.value = &value
	return nil
}

// webTextConfigSubmission is a decoded PUT body. keepMessagesPerHour is set
// when the client omitted messages-per-hour (an older client): the value on
// disk is kept instead of being reset to the default. keepToolProtocol[i] is
// set when models[i] omitted tool-protocol: that alias keeps its value on disk.
type webTextConfigSubmission struct {
	config.WebTextConfig
	keepMessagesPerHour bool
	// keepMaxImages: the client omitted max-images, the value on disk stays.
	keepMaxImages bool
	// keepZipMaxImages / keepZipMaxSizeMB: the client omitted the field,
	// the value on disk stays.
	keepZipMaxImages bool
	keepZipMaxSizeMB bool
	keepToolProtocol []bool
	// keepCodexShape[i]: models[i] omitted codex-shape, that alias keeps
	// its block on disk.
	keepCodexShape []bool
	// keepParallelToolCalls[i]: models[i] omitted parallel-tool-calls, that
	// alias keeps its value on disk.
	keepParallelToolCalls []bool
}

func webTextBadRequest(c *gin.Context, message string, problems []string) {
	if problems == nil {
		problems = []string{}
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": message, "problems": problems})
}

// decodeWebTextConfigRequest decodes exactly one JSON object with known fields.
func decodeWebTextConfigRequest(body io.Reader) (webTextConfigSubmission, error) {
	var req webTextConfigRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if errDecode := dec.Decode(&req); errDecode != nil {
		return webTextConfigSubmission{}, errDecode
	}
	if _, errExtra := dec.Token(); !errors.Is(errExtra, io.EOF) {
		return webTextConfigSubmission{}, errors.New("body must contain a single JSON object")
	}
	if req.Enabled == nil {
		return webTextConfigSubmission{}, errors.New("enabled is required")
	}
	if req.Models == nil {
		return webTextConfigSubmission{}, errors.New("models is required (use [] to clear)")
	}
	models := make([]config.WebTextModel, 0, len(*req.Models))
	keepToolProtocol := make([]bool, 0, len(*req.Models))
	keepCodexShape := make([]bool, 0, len(*req.Models))
	keepParallelToolCalls := make([]bool, 0, len(*req.Models))
	for _, model := range *req.Models {
		models = append(models, model.WebTextModel)
		keepToolProtocol = append(keepToolProtocol, !model.hasToolProtocol)
		keepCodexShape = append(keepCodexShape, !model.hasCodexShape)
		keepParallelToolCalls = append(keepParallelToolCalls, !model.hasParallelToolCalls)
	}
	return webTextConfigSubmission{
		WebTextConfig: config.WebTextConfig{
			Enabled:                  *req.Enabled,
			ErrorStatus:              req.ErrorStatus,
			DiscoveryInterval:        req.DiscoveryInterval,
			MaxConcurrencyPerAccount: req.MaxConcurrencyPerAccount,
			MessagesPerHour:          req.MessagesPerHour.value,
			MaxImages:                optionalIntValue(req.MaxImages),
			ZipMaxImages:             req.ZipMaxImages.value,
			ZipMaxSizeMB:             req.ZipMaxSizeMB.value,
			Models:                   models,
		},
		keepMessagesPerHour:   !req.MessagesPerHour.set,
		keepMaxImages:         !req.MaxImages.set,
		keepZipMaxImages:      !req.ZipMaxImages.set,
		keepZipMaxSizeMB:      !req.ZipMaxSizeMB.set,
		keepToolProtocol:      keepToolProtocol,
		keepCodexShape:        keepCodexShape,
		keepParallelToolCalls: keepParallelToolCalls,
	}, nil
}

// keepDiskToolProtocols copies the on-disk tool-protocol of the same alias
// (case-insensitive) into every model whose PUT entry omitted the field.
// models must be the normalized submission; Normalize reported no warnings,
// so it is index-aligned with keep.
func keepDiskToolProtocols(models []config.WebTextModel, keep []bool, current []config.WebTextModel) {
	for i := range models {
		if i >= len(keep) || !keep[i] {
			continue
		}
		models[i].ToolProtocol = ""
		for _, disk := range current {
			if strings.EqualFold(disk.Alias, models[i].Alias) {
				models[i].ToolProtocol = disk.ToolProtocol
				break
			}
		}
	}
}

// keepDiskCodexShapes copies the on-disk codex-shape block of the same alias
// (case-insensitive) into every model whose PUT entry omitted the field, with
// the alignment rule of keepDiskToolProtocols.
func keepDiskCodexShapes(models []config.WebTextModel, keep []bool, current []config.WebTextModel) {
	for i := range models {
		if i >= len(keep) || !keep[i] {
			continue
		}
		models[i].CodexShape = nil
		for _, disk := range current {
			if strings.EqualFold(disk.Alias, models[i].Alias) {
				if disk.CodexShape != nil {
					copied := *disk.CodexShape
					models[i].CodexShape = &copied
				}
				break
			}
		}
	}
}

// keepDiskParallelToolCalls copies the on-disk parallel-tool-calls of the
// same alias (case-insensitive) into every model whose PUT entry omitted the
// field, with the alignment rule of keepDiskToolProtocols.
func keepDiskParallelToolCalls(models []config.WebTextModel, keep []bool, current []config.WebTextModel) {
	for i := range models {
		if i >= len(keep) || !keep[i] {
			continue
		}
		models[i].ParallelToolCalls = nil
		for _, disk := range current {
			if strings.EqualFold(disk.Alias, models[i].Alias) {
				if disk.ParallelToolCalls != nil {
					value := *disk.ParallelToolCalls
					models[i].ParallelToolCalls = &value
				}
				break
			}
		}
	}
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
	normalized := submitted.WebTextConfig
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
	if submitted.keepMessagesPerHour {
		normalized.MessagesPerHour = current.MessagesPerHour
	}
	if submitted.keepMaxImages {
		normalized.MaxImages = current.MaxImages
	}
	if submitted.keepZipMaxImages {
		normalized.ZipMaxImages = current.ZipMaxImages
	}
	if submitted.keepZipMaxSizeMB {
		normalized.ZipMaxSizeMB = current.ZipMaxSizeMB
	}
	keepDiskToolProtocols(normalized.Models, submitted.keepToolProtocol, current.Models)
	keepDiskCodexShapes(normalized.Models, submitted.keepCodexShape, current.Models)
	keepDiskParallelToolCalls(normalized.Models, submitted.keepParallelToolCalls, current.Models)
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
		return webTextWriteConfig(h.configFilePath, candidate)
	})
}

// writeConfigFile rewrites the config file in place with data, the way the
// other management saves do. data was generated and validated in memory
// first, so only an I/O error during the write itself can leave the file
// incomplete. Writing in place keeps the file's inode, owner, ACLs, labels
// and mount (single-file bind mounts) untouched and never places a copy of
// the config anywhere else.
func writeConfigFile(path string, data []byte) error {
	target := path
	if resolved, errResolve := filepath.EvalSymlinks(path); errResolve == nil {
		target = resolved
	}
	perm := os.FileMode(0o600)
	if info, errStat := os.Stat(target); errStat == nil {
		perm = info.Mode().Perm()
	}
	if errWrite := writeConfigFileInPlace(target, data, perm); errWrite != nil {
		return fmt.Errorf("write failed, the config file may be incomplete: %w", errWrite)
	}
	return nil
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

// optionalIntValue returns the number of o, 0 when omitted or null.
func optionalIntValue(o optionalInt) int {
	if o.value == nil {
		return 0
	}
	return *o.value
}
