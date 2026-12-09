package handlers

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
)

func assertNoWebTextSourceWords(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		lower := strings.ToLower(text)
		for _, word := range []string{"web", "网页", "chatgpt", "conversation", "browser"} {
			if strings.Contains(lower, word) {
				t.Fatalf("client-visible text contains %q: %s", word, text)
			}
		}
	}
}

type rateLimitedTestError struct{ delay time.Duration }

func (e rateLimitedTestError) Error() string {
	return "web text hourly cap reached on chatgpt account"
}
func (e rateLimitedTestError) StatusCode() int              { return http.StatusTooManyRequests }
func (e rateLimitedTestError) WebTextClientCode() string    { return webtextclient.CodeRateLimited }
func (e rateLimitedTestError) RetryAfter() *time.Duration   { d := e.delay; return &d }
func (e rateLimitedTestError) Headers() http.Header         { return http.Header{"X-Web-Source": {"chatgpt"}} }
func (e rateLimitedTestError) WebTextCapAccountKey() string { return "acct" }
func (e rateLimitedTestError) WebTextCapResetAt() time.Time { return time.Now().Add(e.delay) }
func (e rateLimitedTestError) WebTextCapApplied() bool      { return true }

func TestWebTextPublicErrorMessage(t *testing.T) {
	SetWebTextErrorStatus(533)
	t.Cleanup(func() { SetWebTextErrorStatus(0) })

	msg := WebTextPublicErrorMessage(&interfaces.ErrorMessage{StatusCode: 429, Error: rateLimitedTestError{delay: 90 * time.Second}, Addon: http.Header{"X-Web-Source": {"chatgpt"}}})
	var public *webtextclient.Error
	if !errors.As(msg.Error, &public) || public.Code != webtextclient.CodeRateLimited || msg.StatusCode != 533 {
		t.Fatalf("mapped = %+v", msg)
	}
	if got := msg.Addon.Get("Retry-After"); got != "90" || msg.Addon.Get("X-Web-Source") != "" {
		t.Fatalf("addon = %v", msg.Addon)
	}
	assertNoWebTextSourceWords(t, msg.Error.Error())
	if again := WebTextPublicErrorMessage(msg); again != msg {
		t.Fatal("mapping a mapped message must return it unchanged")
	}

	direct := &interfaces.ErrorMessage{StatusCode: 403, DirectResponse: true, Body: []byte("plugin")}
	if WebTextPublicErrorMessage(direct) != direct {
		t.Fatal("a direct plugin response must not be mapped")
	}
	if got := WebTextPublicErrorMessage(&interfaces.ErrorMessage{StatusCode: 500}); got.StatusCode != 533 || !strings.Contains(got.Error.Error(), webtextclient.CodeModelUnavailable) {
		t.Fatalf("error-less message mapped to %+v", got)
	}
	if got := WebTextUnsupportedTransportError(); got.StatusCode != 533 || !strings.Contains(got.Error.Error(), webtextclient.CodeUnsupportedRequest) {
		t.Fatalf("transport rejection = %+v", got)
	}
}
