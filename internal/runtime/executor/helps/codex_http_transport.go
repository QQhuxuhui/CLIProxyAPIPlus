package helps

import (
	"context"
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
	"golang.org/x/net/proxy"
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

// codexProxyDialTimeout bounds the proxy hop (TCP connect, SOCKS handshake or CONNECT). Tests
// shorten it.
var codexProxyDialTimeout = 30 * time.Second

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

// buildCodexStandardTransport returns a fresh transport with net/http's default timeouts. It is
// never cloned from http.DefaultTransport, so settings an SDK embedder placed on the process
// default (dialers, proxy headers, protocol limits, timeouts) cannot leak into Codex traffic.
// Proxies are dialed exactly like the Chrome path, through proxyutil.BuildDialer, so only the TLS
// layer differs from it.
func buildCodexStandardTransport(proxyURL string) (*http.Transport, error) {
	baseDialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	dialContext := baseDialer.DialContext
	if strings.TrimSpace(proxyURL) != "" {
		proxyDialer, mode, errBuild := proxyutil.BuildDialer(proxyURL)
		if errBuild != nil {
			return nil, errBuild
		}
		if mode == proxyutil.ModeProxy && proxyDialer != nil {
			contextDialer, ok := proxyDialer.(proxy.ContextDialer)
			if !ok {
				return nil, fmt.Errorf("proxy dialer does not support context cancellation")
			}
			// net/http dials with a context detached from request cancellation, so a proxy that
			// accepts the connection but never answers CONNECT would hold the socket forever. The
			// proxy dialers close their connection when the context ends; give them a deadline.
			dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dialCtx, cancel := context.WithTimeout(ctx, codexProxyDialTimeout)
				defer cancel()
				return contextDialer.DialContext(dialCtx, network, addr)
			}
		}
		// ModeDirect and ModeInherit dial directly, as the Chrome path does.
	}
	return &http.Transport{
		DialContext:           dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          codexTransportMaxIdleConns,
		MaxIdleConnsPerHost:   codexTransportMaxIdlePerHost,
		IdleConnTimeout:       codexTransportIdleConnTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}, nil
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
	return transport.RoundTrip(withoutTransportReplay(req))
}

// withoutTransportReplay drops GetBody so net/http cannot replay the request on its own (for
// example after an HTTP/2 REFUSED_STREAM): every upstream send then stays under the Codex retry
// admission and call accounting, as with the Chrome path. Client-level redirects keep the
// caller's GetBody because the client rewinds its own request, not this clone.
func withoutTransportReplay(req *http.Request) *http.Request {
	if req == nil || req.GetBody == nil {
		return req
	}
	clone := req.Clone(req.Context())
	clone.GetBody = nil
	return clone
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

// NewCodexSIWCHTTPClient returns the client for Sign in with ChatGPT (SIWC) requests to the
// official API. They leave over the credential's own proxy or bind6 address, through the cached
// per-credential transport: the generic fallback would build a new one for every proxied request.
func NewCodexSIWCHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) *http.Client {
	proxyURL := ResolveProxyURL(cfg, auth)
	if proxyURL == "" && ctx != nil {
		if roundTripper, _ := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); roundTripper != nil {
			return &http.Client{Transport: roundTripper}
		}
	}
	if roundTripper := newCodexStandardRoundTripper(auth, proxyURL); roundTripper != nil {
		return &http.Client{Transport: roundTripper}
	}
	return NewUtlsHTTPClient(ctx, cfg, auth, 0)
}
