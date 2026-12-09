package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// countingSearchSelector counts account selections.
type countingSearchSelector struct{ picks atomic.Int64 }

func (s *countingSearchSelector) Pick(_ context.Context, _ string, _ string, _ coreexecutor.Options, auths []*auth.Auth) (*auth.Auth, error) {
	s.picks.Add(1)
	if len(auths) == 0 {
		return nil, nil
	}
	return auths[0], nil
}

// alphaSearchBannedWords must never reach a client of a web-text alias.
var alphaSearchBannedWords = []string{"chatgpt", "web", "openai", "codex", "backend-api", "conversation", "account", "route", "target"}

func TestCodexAlphaSearchRejectsWebTextAlias(t *testing.T) {
	const alias = "alpha-web-alias"
	auth.SetCodexWebTextModels([]string{alias})
	t.Cleanup(func() { auth.SetCodexWebTextModels(nil) })

	cases := []struct {
		name         string
		model        string
		route        *pluginapi.ModelRouteResponse
		wantRouterCl int
	}{
		{name: "raw alias with thinking suffix", model: alias + "(high)"},
		{
			name:  "plugin tries to move the alias to a normal model",
			model: alias,
			route: &pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetProvider, Target: "codex", TargetModel: "gpt-5-codex"},
			// The raw alias is rejected before the router runs.
			wantRouterCl: 0,
		},
		{
			name:         "normal model routed to the alias",
			model:        "gpt-5-codex",
			route:        &pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetProvider, Target: "codex", TargetModel: alias + "(xhigh)"},
			wantRouterCl: 1,
		},
		{
			// The alias check runs before the provider validation: no
			// internal route error or provider name reaches the client.
			name:         "normal model routed to another provider with the alias",
			model:        "gpt-5-codex",
			route:        &pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetProvider, Target: "openai", TargetModel: alias},
			wantRouterCl: 1,
		},
		{
			name:         "normal model routed to the alias as target",
			model:        "gpt-5-codex",
			route:        &pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetProvider, Target: alias},
			wantRouterCl: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t)
			executor := &codexSearchCaptureExecutor{}
			server.handlers.AuthManager.RegisterExecutor(executor)
			selector := &countingSearchSelector{}
			server.handlers.AuthManager.SetSelector(selector)
			credential := &auth.Auth{ID: "codex-alpha-webtext", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "token"}}
			if _, errRegister := server.handlers.AuthManager.Register(context.Background(), credential); errRegister != nil {
				t.Fatalf("register: %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(credential.ID, "codex", []*registry.ModelInfo{{ID: alias}, {ID: "gpt-5-codex"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
			var router *codexSearchModelRouter
			if tc.route != nil {
				router = &codexSearchModelRouter{response: *tc.route, handled: true}
				server.handlers.SetModelRouterHost(router)
			}

			req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"`+tc.model+`","query":"q"}`))
			req.Header.Set("Authorization", "Bearer test-key")
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.engine.ServeHTTP(rr, req)

			if rr.Code != 529 {
				t.Fatalf("status = %d, want 529; body=%s", rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			if !strings.Contains(body, `"code":"unsupported_request"`) {
				t.Fatalf("body = %s, want unsupported_request", body)
			}
			lower := strings.ToLower(body)
			for _, word := range alphaSearchBannedWords {
				if strings.Contains(lower, word) {
					t.Fatalf("body %s contains banned word %q", body, word)
				}
			}
			if got := selector.picks.Load(); got != 0 {
				t.Fatalf("selections = %d, want 0", got)
			}
			if executor.request != nil || len(executor.authIDs) != 0 {
				t.Fatalf("upstream called: %v", executor.authIDs)
			}
			if router != nil && len(router.requests) != tc.wantRouterCl {
				t.Fatalf("router calls = %d, want %d", len(router.requests), tc.wantRouterCl)
			}
		})
	}
}

// On a Codex provider route the target is the provider key: a web-text
// alias that shares its name ("codex") never rejects the normal search.
func TestCodexAlphaSearchProviderTargetNamedLikeAlias(t *testing.T) {
	auth.SetCodexWebTextModels([]string{"codex"})
	t.Cleanup(func() { auth.SetCodexWebTextModels(nil) })

	server := newTestServer(t)
	executor := &codexSearchCaptureExecutor{}
	server.handlers.AuthManager.RegisterExecutor(executor)
	credential := &auth.Auth{ID: "codex-alpha-provider-alias", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "token"}}
	if _, errRegister := server.handlers.AuthManager.Register(context.Background(), credential); errRegister != nil {
		t.Fatalf("register: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, "codex", []*registry.ModelInfo{{ID: "codex"}, {ID: "gpt-5-codex"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	router := &codexSearchModelRouter{
		response: pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetProvider, Target: "codex", TargetModel: "gpt-5-codex"},
		handled:  true,
	}
	server.handlers.SetModelRouterHost(router)

	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"gpt-5-codex","query":"q"}`))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	server.engine.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "unsupported_request") {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if len(executor.authIDs) != 1 || len(router.requests) != 1 {
		t.Fatalf("upstream calls = %v, router calls = %d", executor.authIDs, len(router.requests))
	}
}
