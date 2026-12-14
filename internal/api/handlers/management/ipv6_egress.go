package management

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// ipv6EgressProvider is the account type the management page configures.
const ipv6EgressProvider = config.DefaultIPv6EgressProvider

// ipv6EgressCoverageTTL bounds how often the credential list is scanned for the coverage count.
const ipv6EgressCoverageTTL = 30 * time.Second

type ipv6EgressCoverage struct {
	// Total counts the provider's credentials, Bound the ones with their own IPv6 address,
	// OwnProxy the ones whose proxy_url keeps them out of it.
	Total    int       `json:"total"`
	Bound    int       `json:"bound"`
	OwnProxy int       `json:"own_proxy"`
	At       time.Time `json:"at"`
}

var ipv6EgressCoverageCache struct {
	sync.Mutex
	key   string
	value ipv6EgressCoverage
}

type ipv6EgressEffective struct {
	Active  bool   `json:"active"`
	Prefix  string `json:"prefix,omitempty"`
	Percent int    `json:"percent"`
	// Legacy is set when the egress comes from a bind6 provider-proxy-url entry.
	Legacy bool `json:"legacy"`
	// BlockedByProviderProxy is set when ipv6-egress is enabled but a provider-proxy-url entry
	// for the provider takes precedence.
	BlockedByProviderProxy bool `json:"blocked_by_provider_proxy"`
	// Subnets is the number of /64 networks inside the prefix.
	Subnets uint64 `json:"subnets"`
}

type ipv6EgressLookup struct {
	Account string `json:"account"`
	Found   bool   `json:"found"`
	// Route is "ipv6", "default" (not selected) or "own_proxy".
	Route   string `json:"route,omitempty"`
	Address string `json:"address,omitempty"`
}

func ipv6EgressSubnets(prefix netip.Prefix) uint64 {
	if bits := prefix.Bits(); bits < 64 {
		if bits <= 1 {
			return 1 << 62
		}
		return 1 << (64 - bits)
	}
	return 1
}

func (h *Handler) ipv6EgressEffective(cfg *config.Config) (ipv6EgressEffective, netip.Prefix) {
	prefix, percent, legacy, ok := cfg.IPv6EgressFor(ipv6EgressProvider)
	out := ipv6EgressEffective{Active: ok, Percent: percent, Legacy: legacy}
	if ok {
		out.Prefix = prefix.String()
		out.Subnets = ipv6EgressSubnets(prefix)
	} else if cfg.IPv6Egress.Enable && cfg.ProviderProxyURL(ipv6EgressProvider) != "" {
		out.BlockedByProviderProxy = true
	}
	return out, prefix
}

func (h *Handler) ipv6EgressCoverage(effective ipv6EgressEffective) ipv6EgressCoverage {
	key := fmt.Sprintf("%t|%s|%d", effective.Active, effective.Prefix, effective.Percent)
	ipv6EgressCoverageCache.Lock()
	defer ipv6EgressCoverageCache.Unlock()
	if ipv6EgressCoverageCache.key == key && time.Since(ipv6EgressCoverageCache.value.At) < ipv6EgressCoverageTTL {
		return ipv6EgressCoverageCache.value
	}
	coverage := ipv6EgressCoverage{At: time.Now()}
	if h.authManager != nil {
		for _, auth := range h.authManager.List() {
			if auth == nil || !strings.EqualFold(auth.Provider, ipv6EgressProvider) || auth.Disabled {
				continue
			}
			coverage.Total++
			switch {
			case strings.TrimSpace(auth.ProxyURL) != "":
				coverage.OwnProxy++
			case effective.Active && proxyutil.Bind6Selected(effective.Percent, auth.ID):
				coverage.Bound++
			}
		}
	}
	ipv6EgressCoverageCache.key, ipv6EgressCoverageCache.value = key, coverage
	return coverage
}

func (h *Handler) ipv6EgressLookup(cfg *config.Config, account string) *ipv6EgressLookup {
	account = strings.TrimSpace(account)
	if account == "" || h.authManager == nil {
		return nil
	}
	out := &ipv6EgressLookup{Account: account}
	needle := strings.ToLower(account)
	for _, auth := range h.authManager.List() {
		if auth == nil || !strings.EqualFold(auth.Provider, ipv6EgressProvider) {
			continue
		}
		email, _ := auth.Metadata["email"].(string)
		if !strings.EqualFold(auth.ID, account) && !strings.EqualFold(email, account) && !strings.Contains(strings.ToLower(auth.ID), needle) {
			continue
		}
		out.Found, out.Account = true, auth.ID
		route := cfg.ResolveProxyURLFor(auth.ProxyURL, auth.Provider, auth.ID)
		prefix, _, isBind6 := proxyutil.ParseBind6(route)
		switch {
		case strings.TrimSpace(auth.ProxyURL) != "":
			out.Route = "own_proxy"
		case isBind6:
			out.Route, out.Address = "ipv6", prefix.Addr().String()
		default:
			out.Route = "default"
		}
		break
	}
	return out
}

// GetIPv6Egress returns the IPv6 egress config, what is in effect, how many credentials it
// covers and the bound/unbound comparison. Query: window (minutes), account (optional lookup).
func (h *Handler) GetIPv6Egress(c *gin.Context) {
	h.mu.Lock()
	cfg := h.cfg
	h.mu.Unlock()
	if cfg == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "configuration is not available"})
		return
	}
	window, _ := strconv.Atoi(c.DefaultQuery("window", "60"))
	effective, _ := h.ipv6EgressEffective(cfg)
	out := gin.H{
		"config":    cfg.IPv6Egress,
		"effective": effective,
		"coverage":  h.ipv6EgressCoverage(effective),
		"stats":     helps.IPv6EgressStatistics().Snapshot(window),
	}
	if lookup := h.ipv6EgressLookup(cfg, c.Query("account")); lookup != nil {
		out["lookup"] = lookup
	}
	c.JSON(http.StatusOK, out)
}

// PutIPv6EgressConfig replaces ipv6-egress (enable, prefix, percent). A legacy bind6
// provider-proxy-url entry for the provider is removed, so the block becomes the only switch.
func (h *Handler) PutIPv6EgressConfig(c *gin.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "configuration is not available"})
		return
	}
	var body struct {
		Enable  bool   `json:"enable"`
		Prefix  string `json:"prefix"`
		Percent int    `json:"percent"`
	}
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	value := h.cfg.IPv6Egress
	value.Enable, value.Prefix, value.Percent = body.Enable, body.Prefix, body.Percent
	if body.Percent < 0 || body.Percent > 100 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "比例需在 0-100 之间"})
		return
	}
	value.Normalize()
	if value.Enable || value.Prefix != "" {
		prefix, errPrefix := value.ParsedPrefix()
		if errPrefix != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "前缀格式不正确，应形如 2001:db8:1:ff80::/57"})
			return
		}
		if prefix.Bits() < 16 || prefix.Bits() > 120 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "前缀长度需在 /16 到 /120 之间"})
			return
		}
	}
	next := h.cfg.CloneForRuntime()
	next.IPv6Egress = value
	if _, _, legacy, ok := next.IPv6EgressFor(ipv6EgressProvider); ok && legacy {
		proxies := make(map[string]string, len(next.ProviderProxyURLs))
		for provider, raw := range next.ProviderProxyURLs {
			if !strings.EqualFold(strings.TrimSpace(provider), ipv6EgressProvider) {
				proxies[provider] = raw
			}
		}
		next.ProviderProxyURLs = normalizedProviderProxyMap(proxies)
	}
	h.persistConfigLocked(c, next)
}

// TestIPv6Egress opens one connection to chatgpt.com from a random address inside "prefix"
// (default: the saved one) and reports the address the far side saw. Body: {"prefix": "..."}.
func (h *Handler) TestIPv6Egress(c *gin.Context) {
	var body struct {
		Prefix string `json:"prefix"`
	}
	_ = c.ShouldBindJSON(&body)
	h.mu.Lock()
	cfg := h.cfg
	h.mu.Unlock()
	value := config.IPv6EgressConfig{Prefix: body.Prefix}
	if strings.TrimSpace(value.Prefix) == "" && cfg != nil {
		if prefix, _, _, ok := cfg.IPv6EgressFor(ipv6EgressProvider); ok {
			value.Prefix = prefix.String()
		} else {
			value.Prefix = cfg.IPv6Egress.Prefix
		}
	}
	prefix, errPrefix := value.ParsedPrefix()
	if errPrefix != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "reason": "bad_prefix", "error": "前缀格式不正确"})
		return
	}
	transport := buildProxyTransport(proxyutil.Bind6URL(prefix, 100))
	if transport == nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "reason": "bad_prefix", "error": "无法使用该前缀"})
		return
	}
	transport.DisableKeepAlives = true
	defer transport.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, "https://chatgpt.com/cdn-cgi/trace", nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	client := &http.Client{Timeout: defaultAPICallTimeout, Transport: transport}
	start := time.Now()
	resp, errDo := client.Do(req)
	latency := time.Since(start).Milliseconds()
	if errDo != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "latency_ms": latency, "reason": ipv6EgressFailureReason(errDo), "error": errDo.Error()})
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("management: close ipv6 egress test body error: %v", errClose)
		}
	}()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	out := gin.H{"status": resp.StatusCode, "latency_ms": latency}
	seen := ""
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, found := strings.Cut(line, "="); found && (k == "ip" || k == "loc" || k == "colo") {
			out[k] = strings.TrimSpace(v)
			if k == "ip" {
				seen = strings.TrimSpace(v)
			}
		}
	}
	addr, errAddr := netip.ParseAddr(seen)
	switch {
	case resp.StatusCode != http.StatusOK:
		out["ok"], out["reason"] = false, "http_status"
	case errAddr != nil || !prefix.Contains(addr):
		// The connection worked but did not leave from the prefix.
		out["ok"], out["reason"] = false, "not_bound"
	default:
		out["ok"] = true
	}
	c.JSON(http.StatusOK, out)
}

// ipv6EgressFailureReason maps a dial error to the host prerequisite that is most likely missing.
func ipv6EgressFailureReason(err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "cannot assign requested address"):
		return "no_local_route"
	case strings.Contains(msg, "network is unreachable"), strings.Contains(msg, "no route to host"), strings.Contains(msg, "address family not supported"):
		return "no_ipv6"
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline exceeded"):
		return "no_return_path"
	default:
		return "other"
	}
}
