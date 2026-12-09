package webimage

import (
	"context"
	"net/http"
	"sync"
	"testing"
)

// languageRecorder records the language headers of every upstream request.
type languageRecorder struct {
	base http.RoundTripper
	mu   sync.Mutex
	seen map[string][2]string
}

func (r *languageRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.seen[req.URL.Path] = [2]string{req.Header.Get("OAI-Language"), req.Header.Get("Accept-Language")}
	r.mu.Unlock()
	return r.base.RoundTrip(req)
}

func TestAcceptLanguageValue(t *testing.T) {
	cases := map[string]string{
		"zh-CN": "zh-CN,zh;q=0.9,en;q=0.8",
		"en-US": "en-US,en;q=0.9",
		"fr-FR": "fr-FR,fr;q=0.9,en;q=0.8",
		"ja-JP": "ja-JP,ja;q=0.9,en;q=0.8",
		"de":    "de,en;q=0.9",
		"en":    "en",
	}
	for tag, want := range cases {
		if got := acceptLanguageValue(tag); got != want {
			t.Errorf("acceptLanguageValue(%q) = %q, want %q", tag, got, want)
		}
	}
}

// The text line sends its request language on every upstream request of the
// conversation (bootstrap, Sentinel, prepare, conversation); without one the
// image line language zh-CN stays.
func TestOpenConversationLanguageHeaders(t *testing.T) {
	for _, tc := range []struct {
		language, oai, accept string
	}{
		{"en-US", "en-US", "en-US,en;q=0.9"},
		{"fr-FR", "fr-FR", "fr-FR,fr;q=0.9,en;q=0.8"},
		{"", "zh-CN", "zh-CN,zh;q=0.9,en;q=0.8"},
	} {
		server, _ := newTextTestServer(t, textServerOptions{})
		executor := newTextTestExecutor(t, server.URL)
		session, errSession := executor.sessions.Get(testTextCredentials())
		if errSession != nil {
			t.Fatal(errSession)
		}
		base := session.Client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		recorder := &languageRecorder{base: base, seen: map[string][2]string{}}
		session.Client.Transport = recorder

		req := testConversationRequest()
		req.Language = tc.language
		resp, errOpen := executor.OpenConversation(context.Background(), testTextCredentials(), req)
		if errOpen != nil {
			t.Fatalf("%q: %v", tc.language, errOpen)
		}
		_ = resp.Body.Close()
		recorder.mu.Lock()
		for _, path := range []string{"/backend-api/f/conversation/prepare", "/backend-api/f/conversation"} {
			if got, ok := recorder.seen[path]; !ok || got[0] != tc.oai || got[1] != tc.accept {
				t.Errorf("%q %s: headers %v (seen %v)", tc.language, path, got, ok)
			}
		}
		for path, got := range recorder.seen {
			if got[0] != tc.oai || got[1] != tc.accept {
				t.Errorf("%q %s: headers %v", tc.language, path, got)
			}
		}
		recorder.mu.Unlock()
	}
}
