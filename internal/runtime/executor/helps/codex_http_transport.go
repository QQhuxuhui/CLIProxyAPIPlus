package helps

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
)

// Codex inference requests (https://chatgpt.com/backend-api/codex/...) leave through a standard
// Go TLS transport cached per credential, matching the official sub2api client: every account
// keeps its own connection pool and reuses it, and no two accounts ever share a connection.
// codex.chrome-upstream-tls restores the previous Chrome fingerprint with one connection per
// request.

const (
	codexInferenceHost       = "chatgpt.com"
	codexInferencePathPrefix = "/backend-api/codex/"

	codexTransportCacheCapacity     = 4096
	codexTransportMaxIdleConns      = 10
	codexTransportMaxIdlePerHost    = 10
	codexTransportIdleConnTimeout   = 90 * time.Second
	codexAccountIdentityDigestBytes = 16
)

type codexTransportKey struct {
	authID          string
	accountIdentity string
	proxyURL        string
}

var codexStandardTransports = NewTransportCache[codexTransportKey](codexTransportCacheCapacity)

// codexStandardTransportBuilder is swapped by tests to observe transport construction.
var codexStandardTransportBuilder = buildCodexStandardTransport

// IsCodexInferenceURL reports whether u targets the Codex inference API on chatgpt.com.
func IsCodexInferenceURL(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || !strings.EqualFold(u.Hostname(), codexInferenceHost) {
		return false
	}
	return strings.HasPrefix(u.Path, codexInferencePathPrefix)
}

// CodexStandardUpstreamEnabled reports whether Codex inference requests use the standard TLS
// transport. The zero config value keeps it enabled.
func CodexStandardUpstreamEnabled(cfg *config.Config) bool {
	return cfg == nil || !cfg.Codex.ChromeUpstreamTLS
}

// codexAccountIdentity distinguishes two accounts that reuse one auth ID, for example after a
// credential file is replaced with another account's tokens.
func codexAccountIdentity(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	if accountID, ok := auth.Metadata["account_id"].(string); ok {
		if trimmed := strings.TrimSpace(accountID); trimmed != "" {
			return trimmed
		}
	}
	if token, ok := auth.Metadata["access_token"].(string); ok {
		if trimmed := strings.TrimSpace(token); trimmed != "" {
			sum := sha256.Sum256([]byte(trimmed))
			return "token:" + hex.EncodeToString(sum[:codexAccountIdentityDigestBytes])
		}
	}
	return ""
}

// codexSOCKS5DefaultPort matches golang.org/x/net/proxy.FromURL, which the Chrome path uses
// through proxyutil.BuildDialer.
const codexSOCKS5DefaultPort = "1080"

// normalizeCodexProxyURL fills in the default SOCKS5 port that proxyutil.BuildHTTPTransport, unlike
// the Chrome path's dialer, does not add on its own. It reports whether the proxy is SOCKS5.
func normalizeCodexProxyURL(raw string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == nil {
		return raw, false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "socks5" && scheme != "socks5h" {
		return raw, false
	}
	if parsed.Port() == "" && parsed.Hostname() != "" {
		parsed.Host = net.JoinHostPort(parsed.Hostname(), codexSOCKS5DefaultPort)
	}
	return parsed.String(), true
}

func buildCodexStandardTransport(proxyURL string) (*http.Transport, error) {
	var transport *http.Transport
	// ownTLSDial is true when the transport is ours to dial TLS on: direct and SOCKS5 transports
	// are cloned from the process default, whose custom TLS dialer would otherwise bypass the
	// SOCKS dialer or change the fingerprint. An HTTPS proxy transport keeps the TLS dialer that
	// proxyutil installs for the proxy hop.
	ownTLSDial := true
	if strings.TrimSpace(proxyURL) != "" {
		normalized, socks := normalizeCodexProxyURL(proxyURL)
		built, _, errBuild := proxyutil.BuildHTTPTransport(normalized)
		if errBuild != nil {
			return nil, errBuild
		}
		transport = built
		if transport != nil && !socks {
			ownTLSDial = transport.Proxy == nil
		}
	}
	if transport == nil {
		// No proxy, or an inherit setting: dial directly without environment proxies, as the
		// Chrome path did.
		transport = proxyutil.NewDirectTransport()
		ownTLSDial = true
	}
	if ownTLSDial {
		transport.DialTLSContext = nil
		transport.DialTLS = nil //nolint:staticcheck // cleared together with DialTLSContext
	}
	// Proxy credentials come only from the credential's own proxy URL, which net/http turns into
	// Proxy-Authorization itself; headers inherited from the process default transport belong to
	// another proxy and must not reach this one.
	transport.ProxyConnectHeader = nil
	transport.GetProxyConnectHeader = nil
	transport.ForceAttemptHTTP2 = true
	transport.MaxIdleConns = codexTransportMaxIdleConns
	transport.MaxIdleConnsPerHost = codexTransportMaxIdlePerHost
	transport.IdleConnTimeout = codexTransportIdleConnTimeout
	transport.MaxConnsPerHost = 0
	transport.TLSClientConfig = nil
	return transport, nil
}

// codexStandardRoundTripper sends one credential's Codex inference requests through its cached
// standard transport.
type codexStandardRoundTripper struct {
	key codexTransportKey
}

func (t *codexStandardRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	transport, err := codexStandardTransports.Get(t.key, func() (*http.Transport, error) {
		return codexStandardTransportBuilder(t.key.proxyURL)
	})
	if err != nil {
		// The request never reaches a transport, so this round tripper owns closing its body.
		if req != nil && req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("codex upstream: invalid proxy %s: %w", proxyutil.Redact(t.key.proxyURL), err)
	}
	return transport.RoundTrip(req)
}

// newCodexStandardRoundTripper returns the standard-TLS round tripper for auth, or nil when the
// credential has no ID and therefore cannot be kept apart from other credentials.
func newCodexStandardRoundTripper(auth *cliproxyauth.Auth, proxyURL string) http.RoundTripper {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return nil
	}
	return &codexStandardRoundTripper{key: codexTransportKey{
		authID:          strings.TrimSpace(auth.ID),
		accountIdentity: codexAccountIdentity(auth),
		proxyURL:        strings.TrimSpace(proxyURL),
	}}
}
