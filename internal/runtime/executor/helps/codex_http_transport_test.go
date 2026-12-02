package helps

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q) error = %v", raw, err)
	}
	return u
}

func TestIsCodexInferenceURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://chatgpt.com/backend-api/codex/responses", true},
		{"https://ChatGPT.com/backend-api/codex/responses/compact", true},
		{"https://chatgpt.com:443/backend-api/codex/models", true},
		{"https://chatgpt.com/backend-api/codex", false},
		{"https://chatgpt.com/backend-api/conversation", false},
		{"https://chatgpt.com/backend-api/wham/usage", false},
		{"http://chatgpt.com/backend-api/codex/responses", false},
		{"https://api.openai.com/backend-api/codex/responses", false},
		{"https://example.com/backend-api/codex/responses", false},
	}
	for _, tc := range cases {
		if got := IsCodexInferenceURL(mustParseURL(t, tc.raw)); got != tc.want {
			t.Errorf("IsCodexInferenceURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
	if IsCodexInferenceURL(nil) {
		t.Error("IsCodexInferenceURL(nil) = true, want false")
	}
}

func TestCodexStandardUpstreamEnabled(t *testing.T) {
	if !CodexStandardUpstreamEnabled(nil) {
		t.Error("nil config should enable the standard upstream")
	}
	if !CodexStandardUpstreamEnabled(&config.Config{}) {
		t.Error("zero config should enable the standard upstream")
	}
	cfg := &config.Config{}
	cfg.Codex.ChromeUpstreamTLS = true
	if CodexStandardUpstreamEnabled(cfg) {
		t.Error("chrome-upstream-tls should disable the standard upstream")
	}
}

func codexAuth(id, accountID, token string) *cliproxyauth.Auth {
	metadata := map[string]any{}
	if accountID != "" {
		metadata["account_id"] = accountID
	}
	if token != "" {
		metadata["access_token"] = token
	}
	return &cliproxyauth.Auth{ID: id, Metadata: metadata}
}

func codexRTKey(t *testing.T, rt http.RoundTripper) codexTransportKey {
	t.Helper()
	standard, ok := rt.(*codexStandardRoundTripper)
	if !ok || standard == nil {
		t.Fatalf("round tripper = %T, want *codexStandardRoundTripper", rt)
	}
	return standard.key
}

func TestNewCodexStandardRoundTripperKeys(t *testing.T) {
	if rt := newCodexStandardRoundTripper(nil, ""); rt != nil {
		t.Fatalf("nil auth should not get a standard round tripper, got %T", rt)
	}
	if rt := newCodexStandardRoundTripper(&cliproxyauth.Auth{ID: "  "}, ""); rt != nil {
		t.Fatalf("auth without ID should not get a standard round tripper, got %T", rt)
	}

	a1 := codexAuth("a.json", "acct-1", "tok-1")
	a1Again := codexAuth("a.json", "acct-1", "tok-1-refreshed")
	b := codexAuth("b.json", "acct-1", "tok-1")
	aReplaced := codexAuth("a.json", "acct-2", "tok-2")
	tokenOnlyA := codexAuth("t.json", "", "tok-a")
	tokenOnlyB := codexAuth("t.json", "", "tok-b")

	if codexRTKey(t, newCodexStandardRoundTripper(a1, "")) != codexRTKey(t, newCodexStandardRoundTripper(a1Again, "")) {
		t.Error("the same account under the same auth ID should share its pool across token refreshes")
	}
	if codexRTKey(t, newCodexStandardRoundTripper(a1, "")) == codexRTKey(t, newCodexStandardRoundTripper(b, "")) {
		t.Error("different auth IDs must not share a pool")
	}
	if codexRTKey(t, newCodexStandardRoundTripper(a1, "")) == codexRTKey(t, newCodexStandardRoundTripper(aReplaced, "")) {
		t.Error("a credential file replaced with another account must get a new pool")
	}
	if codexRTKey(t, newCodexStandardRoundTripper(tokenOnlyA, "")) == codexRTKey(t, newCodexStandardRoundTripper(tokenOnlyB, "")) {
		t.Error("without account_id, different tokens must not share a pool")
	}
	if codexRTKey(t, newCodexStandardRoundTripper(a1, "")) == codexRTKey(t, newCodexStandardRoundTripper(a1, "http://127.0.0.1:1")) {
		t.Error("different proxies must not share a pool")
	}
	if key := codexRTKey(t, newCodexStandardRoundTripper(tokenOnlyA, "")); strings.Contains(key.accountIdentity, "tok-a") {
		t.Errorf("account identity must not contain the raw token: %q", key.accountIdentity)
	}
}

// countingServer counts new TCP connections accepted by an HTTP test server.
func countingServer(t *testing.T) (*httptest.Server, *int64) {
	t.Helper()
	var conns int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt64(&conns, 1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	return server, &conns
}

func doOK(t *testing.T, rt http.RoundTripper, target string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("NewRequest error = %v", err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip error = %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func TestCodexStandardRoundTripperReusesConnectionsPerAccount(t *testing.T) {
	server, conns := countingServer(t)
	target := server.URL + "/backend-api/codex/responses"

	rtA := newCodexStandardRoundTripper(codexAuth("reuse-a.json", "acct-reuse-a", "tok"), "")
	rtAAgain := newCodexStandardRoundTripper(codexAuth("reuse-a.json", "acct-reuse-a", "tok"), "")
	rtB := newCodexStandardRoundTripper(codexAuth("reuse-b.json", "acct-reuse-b", "tok"), "")

	doOK(t, rtA, target)
	doOK(t, rtA, target)
	doOK(t, rtAAgain, target)
	if got := atomic.LoadInt64(conns); got != 1 {
		t.Fatalf("connections after three requests of one account = %d, want 1", got)
	}
	doOK(t, rtB, target)
	if got := atomic.LoadInt64(conns); got != 2 {
		t.Fatalf("connections after a second account = %d, want 2", got)
	}
}

type closeCountingBody struct {
	io.Reader
	closes int64
}

func (b *closeCountingBody) Close() error {
	atomic.AddInt64(&b.closes, 1)
	return nil
}

func TestCodexStandardRoundTripperInvalidProxyFailsClosed(t *testing.T) {
	server, conns := countingServer(t)
	rt := newCodexStandardRoundTripper(codexAuth("bad-proxy.json", "acct-bad", "tok"), "ftp://proxy.invalid:21")
	body := &closeCountingBody{Reader: strings.NewReader("{}")}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL+"/backend-api/codex/responses", body)
	if err != nil {
		t.Fatalf("NewRequest error = %v", err)
	}
	resp, err := rt.RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("RoundTrip with an invalid explicit proxy should fail")
	}
	if !strings.Contains(err.Error(), "invalid proxy") {
		t.Fatalf("error = %v, want an invalid proxy error", err)
	}
	if got := atomic.LoadInt64(&body.closes); got != 1 {
		t.Fatalf("request body closes = %d, want 1", got)
	}
	if got := atomic.LoadInt64(conns); got != 0 {
		t.Fatalf("connections = %d, want 0 (no direct fallback)", got)
	}
}

func TestBuildCodexStandardTransportSurvivesReplacedDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, io.EOF
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	transport, err := buildCodexStandardTransport("")
	if err != nil || transport == nil {
		t.Fatalf("buildCodexStandardTransport() = %v, %v", transport, err)
	}
	if transport.Proxy != nil {
		t.Error("direct transport should not read environment proxies")
	}
	if !transport.ForceAttemptHTTP2 || transport.MaxIdleConnsPerHost != codexTransportMaxIdlePerHost ||
		transport.MaxIdleConns != codexTransportMaxIdleConns || transport.IdleConnTimeout != codexTransportIdleConnTimeout {
		t.Errorf("unexpected transport settings: h2=%v idle=%d perHost=%d timeout=%v",
			transport.ForceAttemptHTTP2, transport.MaxIdleConns, transport.MaxIdleConnsPerHost, transport.IdleConnTimeout)
	}
	if transport.TLSClientConfig != nil {
		t.Error("TLSClientConfig should stay nil to keep the Go default fingerprint")
	}
}

type recordingRT struct {
	mu   sync.Mutex
	name string
	log  *[]string
}

func (r *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	*r.log = append(*r.log, r.name+" "+req.URL.String())
	r.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
}

func TestFallbackRoundTripperRoutesCodexInference(t *testing.T) {
	var log []string
	rt := &fallbackRoundTripper{
		anthropic: &recordingRT{name: "anthropic", log: &log},
		chrome:    &recordingRT{name: "chrome", log: &log},
		fallback:  &recordingRT{name: "fallback", log: &log},
		codex:     &recordingRT{name: "codex", log: &log},
	}
	for _, target := range []string{
		"https://chatgpt.com/backend-api/codex/responses",
		"https://chatgpt.com/backend-api/conversation",
		"https://example.com/backend-api/codex/responses",
	} {
		req, _ := http.NewRequest(http.MethodPost, target, nil)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip(%s) error = %v", target, err)
		}
		_ = resp.Body.Close()
	}
	want := []string{
		"codex https://chatgpt.com/backend-api/codex/responses",
		"chrome https://chatgpt.com/backend-api/conversation",
		"fallback https://example.com/backend-api/codex/responses",
	}
	if strings.Join(log, "\n") != strings.Join(want, "\n") {
		t.Fatalf("routes =\n%s\nwant\n%s", strings.Join(log, "\n"), strings.Join(want, "\n"))
	}

	log = nil
	rt.codex = nil
	req, _ := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip error = %v", err)
	}
	_ = resp.Body.Close()
	if len(log) != 1 || !strings.HasPrefix(log[0], "chrome ") {
		t.Fatalf("without a codex round tripper the request should use chrome, got %v", log)
	}
}

func TestNewUtlsHTTPClientCodexRouteSelection(t *testing.T) {
	auth := codexAuth("select.json", "acct-select", "tok")
	codexRT := func(client *http.Client) http.RoundTripper {
		fallback, ok := client.Transport.(*fallbackRoundTripper)
		if !ok {
			t.Fatalf("transport = %T, want *fallbackRoundTripper", client.Transport)
		}
		return fallback.codex
	}

	if codexRT(NewUtlsHTTPClient(context.Background(), &config.Config{}, auth, 0)) == nil {
		t.Error("default config should route Codex inference through the standard transport")
	}

	chromeCfg := &config.Config{}
	chromeCfg.Codex.ChromeUpstreamTLS = true
	if rt := codexRT(NewUtlsHTTPClient(context.Background(), chromeCfg, auth, 0)); rt != nil {
		t.Errorf("chrome-upstream-tls should keep the Chrome route, got %T", rt)
	}

	if rt := codexRT(NewUtlsHTTPClient(context.Background(), &config.Config{}, &cliproxyauth.Auth{}, 0)); rt != nil {
		t.Errorf("auth without ID should keep the Chrome route, got %T", rt)
	}

	injected := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, io.EOF })
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(injected))
	if rt := codexRT(NewUtlsHTTPClient(ctx, &config.Config{}, auth, 0)); rt != nil {
		t.Errorf("an injected context round tripper without proxy should be kept, got %T", rt)
	}

	proxied := codexAuth("proxied.json", "acct-proxied", "tok")
	proxied.ProxyURL = "http://127.0.0.1:1"
	rt := codexRT(NewUtlsHTTPClient(ctx, &config.Config{}, proxied, 0))
	if rt == nil {
		t.Fatal("an auth with its own proxy should use the standard transport through that proxy")
	}
	if key := codexRTKey(t, rt); key.proxyURL != "http://127.0.0.1:1" {
		t.Errorf("proxy in key = %q, want http://127.0.0.1:1", key.proxyURL)
	}
}

func TestCodexStandardTransportSOCKS5WithoutPortDialsDefaultPort(t *testing.T) {
	transport, err := buildCodexStandardTransport("socks5://127.0.0.1")
	if err != nil {
		t.Fatalf("buildCodexStandardTransport error = %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/responses", nil)
	resp, err := transport.RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Skip("something answered on 127.0.0.1:1080; cannot observe the dial error")
	}
	if strings.Contains(err.Error(), "missing port") {
		t.Fatalf("SOCKS5 proxy without port should dial the default port, got %v", err)
	}
}

func TestCodexStandardTransportDropsDefaultCustomTLSDialer(t *testing.T) {
	var customDials int64
	original := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			atomic.AddInt64(&customDials, 1)
			return nil, io.EOF
		},
	}
	t.Cleanup(func() { http.DefaultTransport = original })

	for _, proxyURL := range []string{"", "direct", "socks5://127.0.0.1:1"} {
		transport, err := buildCodexStandardTransport(proxyURL)
		if err != nil {
			t.Fatalf("buildCodexStandardTransport(%q) error = %v", proxyURL, err)
		}
		if transport.DialTLSContext != nil {
			t.Errorf("proxy %q: a custom default TLS dialer must not be inherited", proxyURL)
		}
	}

	transport, err := buildCodexStandardTransport("socks5://127.0.0.1:1")
	if err != nil {
		t.Fatalf("build error = %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/responses", nil)
	if resp, errRT := transport.RoundTrip(req); errRT == nil {
		_ = resp.Body.Close()
	}
	if got := atomic.LoadInt64(&customDials); got != 0 {
		t.Fatalf("custom default TLS dialer called %d times, want 0 (SOCKS proxy bypassed)", got)
	}
}

func TestCodexStandardTransportDropsInheritedProxyConnectHeader(t *testing.T) {
	var connectAuth []string
	var mu sync.Mutex
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		connectAuth = append(connectAuth, r.Header.Get("Proxy-Authorization"))
		mu.Unlock()
		http.Error(w, "no tunnel", http.StatusForbidden)
	}))
	t.Cleanup(proxyServer.Close)

	original := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		ProxyConnectHeader: http.Header{"Proxy-Authorization": {"Basic ZGVmYXVsdDpzZWNyZXQ="}},
	}
	t.Cleanup(func() { http.DefaultTransport = original })

	transport, err := buildCodexStandardTransport(proxyServer.URL)
	if err != nil {
		t.Fatalf("buildCodexStandardTransport error = %v", err)
	}
	if transport.ProxyConnectHeader != nil || transport.GetProxyConnectHeader != nil {
		t.Fatal("inherited proxy CONNECT headers must be dropped")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/responses", nil)
	if resp, errRT := transport.RoundTrip(req); errRT == nil {
		_ = resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(connectAuth) == 0 {
		t.Fatal("expected a CONNECT request at the credential proxy")
	}
	for _, value := range connectAuth {
		if value != "" {
			t.Fatalf("credential proxy received Proxy-Authorization %q from the default transport", value)
		}
	}
}

func TestCodexStandardTransportExplicitDirectIgnoresDefaultDialer(t *testing.T) {
	server, conns := countingServer(t)
	var defaultDials int64
	original := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			atomic.AddInt64(&defaultDials, 1)
			return nil, io.EOF
		},
	}
	t.Cleanup(func() { http.DefaultTransport = original })

	for i, proxyURL := range []string{"", "direct"} {
		rt := newCodexStandardRoundTripper(codexAuth(fmt.Sprintf("direct-%d.json", i), fmt.Sprintf("acct-direct-%d", i), "tok"), proxyURL)
		doOK(t, rt, server.URL+"/backend-api/codex/responses")
	}
	if got := atomic.LoadInt64(&defaultDials); got != 0 {
		t.Fatalf("process default dialer used %d times, want 0", got)
	}
	if got := atomic.LoadInt64(conns); got != 2 {
		t.Fatalf("direct connections = %d, want 2", got)
	}
}

func TestWithoutTransportReplayDropsGetBody(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("NewRequest error = %v", err)
	}
	if req.GetBody == nil {
		t.Fatal("precondition: strings.Reader body should set GetBody")
	}
	stripped := withoutTransportReplay(req)
	if stripped.GetBody != nil {
		t.Fatal("GetBody must be dropped so the transport cannot replay the request")
	}
	if req.GetBody == nil {
		t.Fatal("the caller's request must keep GetBody for client-level redirects")
	}
	if stripped.Body != req.Body {
		t.Fatal("the stripped request must send the same body")
	}
	if withoutTransportReplay(nil) != nil {
		t.Fatal("nil request should stay nil")
	}
}

func TestCodexStandardTransportClosesStalledProxyConnect(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen error = %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	closed := make(chan struct{}, 1)
	go func() {
		conn, errAccept := listener.Accept()
		if errAccept != nil {
			return
		}
		// Read the CONNECT request but never answer it; report when the client gives up.
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
		closed <- struct{}{}
	}()

	originalTimeout := codexProxyDialTimeout
	codexProxyDialTimeout = 200 * time.Millisecond
	t.Cleanup(func() { codexProxyDialTimeout = originalTimeout })

	transport, err := buildCodexStandardTransport("http://" + listener.Addr().String())
	if err != nil {
		t.Fatalf("buildCodexStandardTransport error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/backend-api/codex/responses", nil)
	if resp, errRT := transport.RoundTrip(req); errRT == nil {
		_ = resp.Body.Close()
		t.Fatal("expected the stalled proxy request to fail")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled proxy connection was not closed after the dial deadline")
	}
}
