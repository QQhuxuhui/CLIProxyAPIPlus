package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextquota"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const webTextQuotaUnavailable = "web text quota is unavailable"

var _ webtextquota.Manager = (*coreauth.Manager)(nil)

// webTextQuotaSwitchTimeout bounds the shutdown of the old service when the
// auth dir changes; on expiry its in-flight probes are aborted.
const webTextQuotaSwitchTimeout = 10 * time.Second

// StartWebTextQuota launches the web text quota service. It runs until
// StopWebTextQuota, which the server calls after HTTP requests drained (D36).
func (h *Handler) StartWebTextQuota(ctx context.Context) {
	if h == nil {
		return
	}
	h.mu.Lock()
	cfg := h.cfg
	h.mu.Unlock()
	if cfg == nil {
		return
	}
	authDir, errResolve := util.ResolveAuthDir(cfg.AuthDir)
	if errResolve != nil || authDir == "" {
		log.WithError(errResolve).Warn("web text quota: auth directory unavailable, quota tracking disabled")
		return
	}
	h.webTextMessagesPerHour.Store(int64(cfg.WebText.EffectiveMessagesPerHour()))
	h.webTextQuotaLife.Lock()
	defer h.webTextQuotaLife.Unlock()
	if h.webTextQuotaStopped || h.webTextQuotaService() != nil {
		return
	}
	h.webTextQuotaCtx = ctx
	h.startWebTextQuotaLocked(authDir)
}

// startWebTextQuotaLocked creates and starts the service of authDir; it loads
// that dir's settings, accounts and caps and registers the hook and observer.
// The caller holds h.webTextQuotaLife.
func (h *Handler) startWebTextQuotaLocked(authDir string) {
	service := webtextquota.New(filepath.Join(authDir, webtextquota.DirName), h.webTextQuotaManager, h.probeWebTextInit, h.webTextQuotaCap)
	h.mu.Lock()
	h.webTextQuota = service
	h.mu.Unlock()
	h.webTextQuotaDir = authDir
	service.Start(h.webTextQuotaCtx)
}

// switchWebTextQuotaDir moves the running service to a changed auth dir: the
// old service is shut down (persisting its state into the old dir; tickets it
// issued keep writing there) before the new dir's service starts. Caps the old
// dir restored stay in the process-wide cap table; they belong to accounts of
// the old dir and are not persisted into the new one (see syncCapsLocked).
func (h *Handler) switchWebTextQuotaDir(cfg *config.Config) {
	h.webTextQuotaLife.Lock()
	defer h.webTextQuotaLife.Unlock()
	old := h.webTextQuotaService()
	if old == nil || h.webTextQuotaStopped {
		return
	}
	authDir, errResolve := util.ResolveAuthDir(cfg.AuthDir)
	if errResolve != nil || authDir == "" || authDir == h.webTextQuotaDir {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), webTextQuotaSwitchTimeout)
	errShutdown := old.Shutdown(ctx)
	cancel()
	if errShutdown != nil {
		log.WithError(errShutdown).Warn("web text quota: shutdown for auth directory switch incomplete")
	}
	log.Info("web text quota: auth directory changed, state reloaded")
	h.startWebTextQuotaLocked(authDir)
}

// StopWebTextQuota shuts the service down synchronously and persists its state.
func (h *Handler) StopWebTextQuota(ctx context.Context) {
	if h == nil {
		return
	}
	h.webTextQuotaLife.Lock()
	defer h.webTextQuotaLife.Unlock()
	h.webTextQuotaStopped = true
	service := h.webTextQuotaService()
	if service == nil {
		return
	}
	if errShutdown := service.Shutdown(ctx); errShutdown != nil {
		log.WithError(errShutdown).Warn("web text quota: shutdown incomplete")
	}
}

func (h *Handler) webTextQuotaService() *webtextquota.Service {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.webTextQuota
}

func (h *Handler) webTextQuotaManager() webtextquota.Manager {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.authManager == nil {
		return nil
	}
	return h.authManager
}

// webTextQuotaCap is read on the request path, so it uses an atomic copy of
// the configured value instead of h.mu.
func (h *Handler) webTextQuotaCap() int {
	return int(h.webTextMessagesPerHour.Load())
}

// webTextQuotaConfigChanged applies a reloaded messages-per-hour value.
func (h *Handler) webTextQuotaConfigChanged(cfg *config.Config) {
	if cfg == nil {
		return
	}
	h.webTextMessagesPerHour.Store(int64(cfg.WebText.EffectiveMessagesPerHour()))
	h.switchWebTextQuotaDir(cfg)
	if service := h.webTextQuotaService(); service != nil {
		service.ConfigChanged()
	}
}

// probeWebTextInit runs the read-only init call for one credential and
// reports the account key and token fingerprint actually used.
func (h *Handler) probeWebTextInit(ctx context.Context, authID string) (webtextquota.ProbeResult, error) {
	manager := h.webTextQuotaAuthManager()
	if manager == nil {
		return webtextquota.ProbeResult{}, errors.New("auth manager is not available")
	}
	auth, ok := manager.GetByID(authID)
	if !ok || auth == nil {
		return webtextquota.ProbeResult{}, errors.New("credential not found")
	}
	result := webtextquota.ProbeResult{AccountKey: coreauth.CodexWebTextAccountKey(auth)}
	if digest := coreauth.AccessTokenSHA256(auth); len(digest) >= 16 {
		result.Fingerprint = digest[:16]
	}
	info, errFetch := webtext.FetchInit(ctx, auth)
	result.Info = info
	var upstream *webimage.UpstreamError
	if errors.As(errFetch, &upstream) && upstream != nil {
		result.Status = upstream.Status
	}
	return result, errFetch
}

func (h *Handler) webTextQuotaAuthManager() *coreauth.Manager {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.authManager
}

// GetWebTextQuota returns the pool summary and one page of accounts.
func (h *Handler) GetWebTextQuota(c *gin.Context) {
	service := h.webTextQuotaService()
	if service == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": webTextQuotaUnavailable})
		return
	}
	status := strings.TrimSpace(c.Query("status"))
	if !webtextquota.ValidStatusFilter(status) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status filter"})
		return
	}
	page, size := webtextquota.PageParams(queryInt(c, "page"), queryInt(c, "size"))
	summary, rows, total := service.Report(status, page, size)
	c.JSON(http.StatusOK, gin.H{"summary": summary, "accounts": rows, "page": page, "size": size, "total_filtered": total})
}

func queryInt(c *gin.Context, name string) int {
	value, errParse := strconv.Atoi(strings.TrimSpace(c.Query(name)))
	if errParse != nil {
		return 0
	}
	return value
}

// PutWebTextQuotaSettings replaces the scan settings and applies them at once.
func (h *Handler) PutWebTextQuotaSettings(c *gin.Context) {
	service := h.webTextQuotaService()
	if service == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": webTextQuotaUnavailable})
		return
	}
	next := service.Settings()
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if errDecode := decoder.Decode(&next); errDecode != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errDecode.Error()})
		return
	}
	if errUpdate := service.UpdateSettings(next); errUpdate != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errUpdate.Error()})
		return
	}
	c.JSON(http.StatusOK, next)
}

// PostWebTextQuotaScan starts a manual scan.
func (h *Handler) PostWebTextQuotaScan(c *gin.Context) {
	service := h.webTextQuotaService()
	if service == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": webTextQuotaUnavailable})
		return
	}
	queued, errScan := service.Scan(c.Request.Context())
	switch {
	case errors.Is(errScan, webtextquota.ErrScanBusy):
		c.JSON(http.StatusConflict, gin.H{"error": "scan already running"})
	case errScan != nil:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": webTextQuotaUnavailable})
	default:
		c.JSON(http.StatusAccepted, gin.H{"queued": queued})
	}
}
