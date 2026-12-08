package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

func publishWebTextAlias(t *testing.T, alias string) config.WebTextConfig {
	t.Helper()
	wt := config.WebTextConfig{Enabled: true, ErrorStatus: 529, Models: []config.WebTextModel{{Alias: alias, Candidates: []config.WebTextCandidate{{Model: "gpt-6-t-mini"}}}}}
	webtext.SetEffectiveAliases(wt, []string{alias})
	t.Cleanup(func() { webtext.SetEffectiveAliases(config.WebTextConfig{}, nil) })
	return wt
}

func webTextDispatchOAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: "oauth-1", Provider: "codex", Metadata: map[string]any{"access_token": "tok", "account_id": "acc"}}
}

func TestCodexAutoExecutorWebTextAliasOnAPIKeyUsesCodexPath(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer server.Close()
	cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}}
	cfg.WebText = publishWebTextAlias(t, "web-a")
	exec := NewCodexAutoExecutor(cfg)
	auth := &cliproxyauth.Auth{ID: "key-1", Provider: "codex", Attributes: map[string]string{"api_key": "sk-test", "base_url": server.URL}}
	payload := []byte(`{"model":"web-a","input":"hi"}`)
	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "web-a", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload})
	if err == nil {
		t.Fatal("expected upstream error")
	}
	var gw *webtext.GatewayError
	if errors.As(err, &gw) {
		t.Fatalf("API key request reached the web text line: %v", err)
	}
	if hits.Load() == 0 {
		t.Fatal("codex upstream was not called")
	}
}

func TestCodexAutoExecutorWebTextLocalRejections(t *testing.T) {
	cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}}
	cfg.WebText = publishWebTextAlias(t, "web-a")
	exec := NewCodexAutoExecutor(cfg)
	if exec.webTextExec == nil {
		t.Fatal("web text executor not constructed")
	}
	responses := []byte(`{"model":"web-a","input":"hi"}`)
	cases := []struct {
		name    string
		ctx     context.Context
		model   string
		payload []byte
		alt     string
		code    string
		status  int
	}{
		{"downstream websocket", cliproxyexecutor.WithDownstreamWebsocket(context.Background()), "web-a", responses, "", webtext.CodeUnsupportedTransport, 529},
		{"required upstream websocket", cliproxyexecutor.WithRequiredUpstreamWebsocket(context.Background()), "web-a", responses, "", webtext.CodeUnsupportedHistory, 529},
		{"compact", context.Background(), "web-a", responses, "responses/compact", webtext.CodeUnsupportedOperation, http.StatusBadRequest},
		{"previous_response_id", context.Background(), "WEB-A(high)", []byte(`{"model":"web-a","previous_response_id":"resp_1","input":"hi"}`), "", webtext.CodeUnsupportedHistory, 529},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: tc.model, Payload: tc.payload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: tc.payload, Alt: tc.alt}
			check := func(err error) {
				t.Helper()
				var gw *webtext.GatewayError
				if !errors.As(err, &gw) || gw.Code != tc.code || gw.StatusCode() != tc.status {
					t.Fatalf("got %v, want %s/%d", err, tc.code, tc.status)
				}
			}
			_, err := exec.Execute(tc.ctx, webTextDispatchOAuth(), req, opts)
			check(err)
			if tc.alt == "" {
				opts.Stream = true
				_, err = exec.ExecuteStream(tc.ctx, webTextDispatchOAuth(), req, opts)
				check(err)
			}
		})
	}
}

func TestCodexAutoExecutorWebTextCountTokens(t *testing.T) {
	cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}}
	cfg.WebText = publishWebTextAlias(t, "web-a")
	exec := NewCodexAutoExecutor(cfg)
	payload := []byte(`{"model":"web-a","input":"hello there"}`)
	resp, err := exec.CountTokens(context.Background(), webTextDispatchOAuth(), cliproxyexecutor.Request{Model: "web-a", Payload: payload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload})
	if err != nil {
		t.Fatalf("CountTokens: %v", err)
	}
	if !resp.UsageEstimated {
		t.Fatal("web text count must be marked estimated")
	}
}
