package webtextclient

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type classified struct{ code string }

func (c classified) Error() string {
	return "web conversation returned status 401 from chatgpt browser"
}
func (c classified) WebTextClientCode() string { return c.code }

var bannedWords = []string{"web", "网页", "chatgpt", "conversation", "browser"}

func assertNeutral(t *testing.T, e *Error) {
	t.Helper()
	body := strings.ToLower(e.Error())
	for _, word := range bannedWords {
		if strings.Contains(body, word) {
			t.Fatalf("public error %s contains %q", body, word)
		}
	}
}

func TestMapCodesAndNeutralText(t *testing.T) {
	codes := []string{CodeContextLength, CodeUnsupportedInput, CodeUnsupportedRequest, CodeModelUnavailable, CodeRateLimited, CodeInvalidRequest}
	for _, code := range codes {
		got := Map(classified{code: code}, 0, nil)
		if got.Code != code || got.StatusCode() != DefaultStatus || got.Message == "" || got.Type == "" {
			t.Fatalf("code %s mapped to %+v", code, got)
		}
		assertNeutral(t, got)
	}
	unknown := Map(errors.New("web text account is at its concurrency limit"), 529, nil)
	if unknown.Code != CodeModelUnavailable {
		t.Fatalf("unknown error mapped to %s", unknown.Code)
	}
	assertNeutral(t, unknown)
	wrapped := Map(fmt.Errorf("outer: %w", classified{code: CodeUnsupportedInput}), 503, nil)
	if wrapped.Code != CodeUnsupportedInput || wrapped.StatusCode() != 503 {
		t.Fatalf("wrapped error mapped to %+v", wrapped)
	}
	bogus := Map(classified{code: "something_else"}, 0, nil)
	if bogus.Code != CodeModelUnavailable {
		t.Fatalf("an unknown class must fall back to model_unavailable, got %s", bogus.Code)
	}
}

func TestMapIsIdempotentAndRetryAfterOnlyForRateLimited(t *testing.T) {
	delay := 90 * time.Second
	limited := Map(classified{code: CodeRateLimited}, 529, &delay)
	if limited.Headers().Get("Retry-After") != "90" {
		t.Fatalf("retry-after = %q", limited.Headers().Get("Retry-After"))
	}
	if again := Map(limited, 400, nil); again != limited {
		t.Fatal("mapping a mapped error must return it unchanged")
	}
	if other := Map(classified{code: CodeModelUnavailable}, 529, &delay); other.Headers() != nil {
		t.Fatal("only rate-limited errors carry Retry-After")
	}
}

// Downstream gateways (sub2api) treat context-window errors as request errors
// and do not fail over; the public input-too-long error must not look like one.
func TestInputTooLongAvoidsContextWindowWording(t *testing.T) {
	got := Map(classified{code: CodeContextLength}, 529, nil)
	if got.Code != "input_too_long" || got.StatusCode() != 529 {
		t.Fatalf("mapped to %+v", got)
	}
	body := strings.ToLower(got.Error())
	for _, phrase := range []string{"context_length_exceeded", "context_too_large", "context window", "context length", "maximum context", "token limit"} {
		if strings.Contains(body, phrase) {
			t.Fatalf("public error %s contains %q", body, phrase)
		}
	}
}

type fixedStatus struct {
	classified
	status int
}

func (f fixedStatus) WebTextClientStatus() int { return f.status }

// An error that reports its own public status keeps it whatever web text
// error status is configured; an out-of-range value is ignored.
func TestMapPrefersErrorOwnStatus(t *testing.T) {
	got := Map(fmt.Errorf("outer: %w", fixedStatus{classified{CodeInvalidRequest}, 529}), 503, nil)
	if got.StatusCode() != 529 || got.Code != CodeInvalidRequest {
		t.Fatalf("mapped to %+v", got)
	}
	if bad := Map(fixedStatus{classified{CodeInvalidRequest}, 200}, 503, nil); bad.StatusCode() != 503 {
		t.Fatalf("an out-of-range own status must be ignored: %+v", bad)
	}
	if none := Map(fixedStatus{classified{CodeInvalidRequest}, 0}, 503, nil); none.StatusCode() != 503 {
		t.Fatalf("zero own status keeps the configured one: %+v", none)
	}
}
