package webimage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

type textServerOptions struct {
	prepareStatus      int
	prepareBody        string
	conversationStatus int
	conversationBody   string
	conversationHeader http.Header
}

type textServerCapture struct {
	mu               sync.Mutex
	paths            []string
	prepareBody      map[string]any
	conversationBody map[string]any
	conversationHdr  http.Header
}

func newTextTestServer(t *testing.T, opts textServerOptions) (*httptest.Server, *textServerCapture) {
	t.Helper()
	capture := &textServerCapture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capture.mu.Lock()
		capture.paths = append(capture.paths, r.Method+" "+r.URL.Path)
		capture.mu.Unlock()
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, `<!doctype html><title>ChatGPT</title>`)
		case "/backend-api/sentinel/chat-requirements/prepare":
			_, _ = io.WriteString(w, `{"prepare_token":"prepare-token","proofofwork":{"required":false},"turnstile":{"required":false}}`)
		case "/backend-api/sentinel/chat-requirements/finalize":
			_, _ = io.WriteString(w, `{"token":"final-requirements-token"}`)
		case "/backend-api/f/conversation/prepare":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			capture.mu.Lock()
			capture.prepareBody = body
			capture.mu.Unlock()
			if opts.prepareStatus != 0 && opts.prepareStatus != http.StatusOK {
				w.WriteHeader(opts.prepareStatus)
				_, _ = io.WriteString(w, opts.prepareBody)
				return
			}
			w.Header().Set("X-Conduit-Token", "prepared-conduit")
			_, _ = io.WriteString(w, `{}`)
		case "/backend-api/f/conversation":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			capture.mu.Lock()
			capture.conversationBody = body
			capture.conversationHdr = r.Header.Clone()
			capture.mu.Unlock()
			for name, values := range opts.conversationHeader {
				for _, value := range values {
					w.Header().Add(name, value)
				}
			}
			if opts.conversationStatus != 0 && opts.conversationStatus != http.StatusOK {
				w.WriteHeader(opts.conversationStatus)
				_, _ = io.WriteString(w, opts.conversationBody)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"v\":\"hello\"}\n\ndata: [DONE]\n\n")
		case "/backend-api/models":
			if r.URL.Query().Get("history_and_training_disabled") != "false" {
				t.Errorf("models query = %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6-t-mini"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, capture
}

func newTextTestExecutor(t *testing.T, baseURL string) *Executor {
	t.Helper()
	cfg := &config.Config{}
	cfg.SetWebImageDefaults()
	executor := NewExecutor(cfg, WithBaseURL(baseURL), WithBrowserVectorFactory(func(*Session) BrowserVector {
		return fixedBrowserVector()
	}))
	t.Cleanup(executor.Close)
	return executor
}

func testTextCredentials() Credentials {
	return Credentials{AccessToken: "access-token", AccountID: "account-id", AuthID: "auth-id"}
}

func testConversationRequest() ConversationRequest {
	return ConversationRequest{
		Model: "gpt-6-t-mini",
		Messages: []map[string]any{{
			"id":       "msg-1",
			"author":   map[string]any{"role": "user"},
			"content":  map[string]any{"content_type": "text", "parts": []any{"hi there"}},
			"metadata": map[string]any{},
		}},
		Extra:            map[string]any{"thinking_effort": "high"},
		PromptForPrepare: "hi there",
	}
}

func TestOpenConversationReturnsStream(t *testing.T) {
	server, capture := newTextTestServer(t, textServerOptions{})
	executor := newTextTestExecutor(t, server.URL)

	response, errOpen := executor.OpenConversation(context.Background(), testTextCredentials(), testConversationRequest())
	if errOpen != nil {
		t.Fatalf("OpenConversation() error = %v", errOpen)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	data, _ := io.ReadAll(response.Body)
	if !strings.Contains(string(data), "hello") {
		t.Fatalf("stream = %q", data)
	}

	capture.mu.Lock()
	defer capture.mu.Unlock()
	wantPaths := []string{
		"GET /",
		"POST /backend-api/sentinel/chat-requirements/prepare",
		"POST /backend-api/sentinel/chat-requirements/finalize",
		"POST /backend-api/f/conversation/prepare",
		"POST /backend-api/f/conversation",
	}
	if strings.Join(capture.paths, "\n") != strings.Join(wantPaths, "\n") {
		t.Fatalf("paths = %v", capture.paths)
	}

	prep := capture.prepareBody
	if prep["model"] != "gpt-6-t-mini" || prep["thinking_effort"] != "high" {
		t.Fatalf("prepare body = %#v", prep)
	}
	if hints, ok := prep["system_hints"].([]any); !ok || len(hints) != 0 {
		t.Fatalf("prepare system_hints = %#v", prep["system_hints"])
	}
	if prep["supports_buffering"] != true {
		t.Fatalf("prepare supports_buffering = %#v", prep["supports_buffering"])
	}
	if !strings.Contains(mustJSON(t, prep["partial_query"]), "hi there") {
		t.Fatalf("prepare partial_query = %#v", prep["partial_query"])
	}

	conv := capture.conversationBody
	if conv["history_and_training_disabled"] != true || conv["thinking_effort"] != "high" || conv["model"] != "gpt-6-t-mini" {
		t.Fatalf("conversation body = %#v", conv)
	}
	if conv["parent_message_id"] != prep["parent_message_id"] || conv["parent_message_id"] == "" {
		t.Fatalf("parent ids differ: %v vs %v", conv["parent_message_id"], prep["parent_message_id"])
	}
	if encodings := mustJSON(t, conv["supported_encodings"]); encodings != `["v1"]` {
		t.Fatalf("supported_encodings = %s", encodings)
	}
	if prep["supports_dil_v2"] != false || conv["supports_dil_v2"] != false {
		t.Fatalf("supports_dil_v2 must be false: prepare %#v conversation %#v", prep["supports_dil_v2"], conv["supports_dil_v2"])
	}
	if strings.Contains(mustJSON(t, conv), "picture_v2") || strings.Contains(mustJSON(t, prep), "picture_v2") {
		t.Fatal("text bodies must not contain picture_v2")
	}
	messages, _ := conv["messages"].([]any)
	if len(messages) != 1 || !strings.Contains(mustJSON(t, messages[0]), "msg-1") {
		t.Fatalf("messages = %#v", conv["messages"])
	}
	hdr := capture.conversationHdr
	if hdr.Get("Accept") != "text/event-stream" || hdr.Get("X-Conduit-Token") != "prepared-conduit" || hdr.Get("X-OAI-Turn-Trace-ID") == "" {
		t.Fatalf("conversation headers = %v", hdr)
	}
	if hdr.Get("OpenAI-Sentinel-Chat-Requirements-Token") != "final-requirements-token" {
		t.Fatalf("sentinel header = %q", hdr.Get("OpenAI-Sentinel-Chat-Requirements-Token"))
	}
}

func TestOpenConversationPrepareErrorCode(t *testing.T) {
	server, capture := newTextTestServer(t, textServerOptions{
		prepareStatus: http.StatusBadRequest,
		prepareBody:   `{"detail":{"code":"message_length_exceeds_limit","message":"too long"}}`,
	})
	executor := newTextTestExecutor(t, server.URL)

	_, errOpen := executor.OpenConversation(context.Background(), testTextCredentials(), testConversationRequest())
	var upstream *UpstreamError
	if !errors.As(errOpen, &upstream) {
		t.Fatalf("error = %T %v, want *UpstreamError", errOpen, errOpen)
	}
	if upstream.Stage != "prepare" || upstream.Status != http.StatusBadRequest || upstream.Code != "message_length_exceeds_limit" || upstream.ModelNotFound {
		t.Fatalf("upstream = %+v", upstream)
	}
	var statusErr *StatusError
	if !errors.As(errOpen, &statusErr) {
		t.Fatal("wrapped StatusError not reachable")
	}
	if upstream.StatusCode() != statusErr.StatusCode() {
		t.Fatalf("StatusCode() = %d, want classified %d", upstream.StatusCode(), statusErr.StatusCode())
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	for _, path := range capture.paths {
		if path == "POST /backend-api/f/conversation" {
			t.Fatal("conversation must not be called after prepare failure")
		}
	}
}

func TestOpenConversationErrorClassification(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		body          string
		header        http.Header
		code          string
		modelNotFound bool
		check         func(t *testing.T, upstream *UpstreamError)
	}{
		{
			name: "model not found code", status: http.StatusNotFound,
			body: `{"detail":{"code":"model_not_found"}}`, code: "model_not_found", modelNotFound: true,
		},
		{
			name: "model not found message", status: http.StatusNotFound,
			body: `{"detail":"Model not found"}`, modelNotFound: true,
		},
		{
			name: "plain 404", status: http.StatusNotFound,
			body: `{"detail":"Not Found"}`, modelNotFound: false,
		},
		{
			name: "error.code", status: http.StatusBadRequest,
			body: `{"error":{"code":"message_length_exceeds_limit"}}`, code: "message_length_exceeds_limit",
		},
		{
			name: "revoked token", status: http.StatusUnauthorized,
			body: `{"error":{"message":"token revoked","code":"token_invalidated"}}`, code: "token_invalidated",
			check: func(t *testing.T, upstream *UpstreamError) {
				if upstream.StatusCode() != http.StatusUnauthorized {
					t.Fatalf("StatusCode() = %d, want 401", upstream.StatusCode())
				}
				if !strings.Contains(upstream.Err.Error(), "token_invalidated") {
					t.Fatalf("wrapped error = %q, want revocation code", upstream.Err.Error())
				}
			},
		},
		{
			name: "rate limit", status: http.StatusTooManyRequests,
			body: `{"detail":"slow down"}`, header: http.Header{"Retry-After": []string{"42"}},
			check: func(t *testing.T, upstream *UpstreamError) {
				if upstream.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("StatusCode() = %d, want 429", upstream.StatusCode())
				}
				retry := upstream.RetryAfter()
				if retry == nil || *retry != 42*time.Second {
					t.Fatalf("RetryAfter() = %v, want 42s", retry)
				}
			},
		},
		{
			name: "cloudflare", status: http.StatusForbidden,
			body: `<html>cloudflare cf-chl</html>`,
			check: func(t *testing.T, upstream *UpstreamError) {
				if upstream.StatusCode() != http.StatusServiceUnavailable {
					t.Fatalf("StatusCode() = %d, want 503", upstream.StatusCode())
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newTextTestServer(t, textServerOptions{
				conversationStatus: tc.status,
				conversationBody:   tc.body,
				conversationHeader: tc.header,
			})
			executor := newTextTestExecutor(t, server.URL)
			_, errOpen := executor.OpenConversation(context.Background(), testTextCredentials(), testConversationRequest())
			var upstream *UpstreamError
			if !errors.As(errOpen, &upstream) {
				t.Fatalf("error = %T %v, want *UpstreamError", errOpen, errOpen)
			}
			if upstream.Stage != "conversation" || upstream.Status != tc.status || upstream.Code != tc.code || upstream.ModelNotFound != tc.modelNotFound {
				t.Fatalf("upstream = %+v", upstream)
			}
			if tc.check != nil {
				tc.check(t, upstream)
			}
		})
	}
}

func TestFetchModelsReturnsBody(t *testing.T) {
	server, _ := newTextTestServer(t, textServerOptions{})
	executor := newTextTestExecutor(t, server.URL)
	data, errFetch := executor.FetchModels(context.Background(), testTextCredentials())
	if errFetch != nil {
		t.Fatalf("FetchModels() error = %v", errFetch)
	}
	if string(data) != `{"models":[{"slug":"gpt-6-t-mini"}]}` {
		t.Fatalf("body = %q", data)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		t.Fatalf("marshal: %v", errMarshal)
	}
	return string(data)
}
