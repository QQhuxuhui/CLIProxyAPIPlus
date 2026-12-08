package executor

import (
	"context"
	"errors"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// A request the handler routed as normal must not run on the web line when its
// model became a web alias afterwards; a request routed as web still does.
func TestCodexAutoExecutorWebTextRoutingConflict(t *testing.T) {
	cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}}
	cfg.WebText = publishWebTextAlias(t, "web-a")
	exec := NewCodexAutoExecutor(cfg)
	payload := []byte(`{"model":"web-a","input":"hello there"}`)
	req := cliproxyexecutor.Request{Model: "web-a", Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload}

	normal := cliproxyexecutor.WithWebTextRouting(context.Background(), false)
	check := func(name string, err error) {
		t.Helper()
		var gw *webtext.GatewayError
		if !errors.As(err, &gw) || gw.Code != "web_text_config_changed" || gw.StatusCode() != 529 {
			t.Fatalf("%s: got %v, want web_text_config_changed/529", name, err)
		}
	}
	_, err := exec.Execute(normal, webTextDispatchOAuth(), req, opts)
	check("Execute", err)
	_, err = exec.ExecuteStream(normal, webTextDispatchOAuth(), req, opts)
	check("ExecuteStream", err)
	_, err = exec.CountTokens(normal, webTextDispatchOAuth(), req, opts)
	check("CountTokens", err)

	web := cliproxyexecutor.WithWebTextRouting(context.Background(), true)
	resp, err := exec.CountTokens(web, webTextDispatchOAuth(), req, opts)
	if err != nil || !resp.UsageEstimated {
		t.Fatalf("routed-as-web CountTokens = %+v, %v; want the web estimate", resp, err)
	}
}
