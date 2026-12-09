package handlers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

const webTextRaceBodyMarker = "WEBTEXT-RACE-SECRET-91c2"

// webTextGatewayErrorExecutor fails every request with a web-text gateway status
// and counts the calls it receives.
type webTextGatewayErrorExecutor struct{ calls *atomic.Int64 }

func (e webTextGatewayErrorExecutor) record() {
	if e.calls != nil {
		e.calls.Add(1)
	}
}

type webTextGatewayTestError struct{}

func (webTextGatewayTestError) Error() string {
	return `{"error":{"message":"previous_response_id is not supported","code":"unsupported_parameter"}}`
}
func (webTextGatewayTestError) StatusCode() int       { return 529 }
func (webTextGatewayTestError) IsRequestScoped() bool { return true }
func (webTextGatewayTestError) IsLocalTerminal() bool { return true }

func (webTextGatewayErrorExecutor) Identifier() string { return "codex" }
func (e webTextGatewayErrorExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	e.record()
	return coreexecutor.Response{}, webTextGatewayTestError{}
}
func (e webTextGatewayErrorExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.record()
	return nil, webTextGatewayTestError{}
}
func (webTextGatewayErrorExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}
func (e webTextGatewayErrorExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	e.record()
	return coreexecutor.Response{}, webTextGatewayTestError{}
}
func (webTextGatewayErrorExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// gatedBody delivers head, then blocks until release is closed, then delivers tail.
type gatedBody struct {
	head, tail []byte
	reachedGap chan struct{}
	release    chan struct{}
	gapOnce    sync.Once
	stage      int
}

func (b *gatedBody) Read(p []byte) (int, error) {
	for {
		switch b.stage {
		case 0:
			if len(b.head) == 0 {
				b.stage = 1
				continue
			}
			n := copy(p, b.head)
			b.head = b.head[n:]
			return n, nil
		case 1:
			b.gapOnce.Do(func() { close(b.reachedGap) })
			<-b.release
			b.stage = 2
		default:
			if len(b.tail) == 0 {
				return 0, io.EOF
			}
			n := copy(p, b.tail)
			b.tail = b.tail[n:]
			return n, nil
		}
	}
}

func countRequestLogTempParts(t *testing.T, dir string) int {
	t.Helper()
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		t.Fatalf("read logs dir: %v", errRead)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "request-log-parts-") {
			count++
		}
	}
	return count
}

func readRequestErrorLogs(t *testing.T, dir string) [][]byte {
	t.Helper()
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		t.Fatalf("read logs dir: %v", errRead)
	}
	var logs [][]byte
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "error-") && strings.HasSuffix(entry.Name(), ".log") {
			content, errFile := os.ReadFile(filepath.Join(dir, entry.Name()))
			if errFile != nil {
				t.Fatalf("read error log: %v", errFile)
			}
			logs = append(logs, content)
		}
	}
	return logs
}

// TestWebTextAliasPublishedAfterLoggingDecisionRejectsRequest covers the hot-reload
// race: the request-log middleware classifies the request while no web-text alias is
// published (so its body is captured or spooled for error logs), and a reload
// publishes the alias before routing. The request must not run on the web line: it
// fails locally with the public model_unavailable error, and no body reaches disk afterwards nor
// the error log (G33).
func TestWebTextAliasPublishedAfterLoggingDecisionRejectsRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const gatewayStatus = 531
	SetWebTextErrorStatus(gatewayStatus)
	t.Cleanup(func() { SetWebTextErrorStatus(0) })
	for _, tc := range []struct {
		name    string
		large   bool
		chunked bool
		stream  bool
		count   bool
	}{
		{name: "small-known-length"},
		{name: "small-known-length-stream", stream: true},
		{name: "small-known-length-count", count: true},
		{name: "large-known-length", large: true},
		{name: "large-chunked", large: true, chunked: true},
		{name: "small-chunked", chunked: true},
		{name: "large-chunked-stream", large: true, chunked: true, stream: true},
		{name: "large-chunked-count", large: true, chunked: true, count: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coreauth.SetCodexWebTextModels(nil)
			t.Cleanup(func() { coreauth.SetCodexWebTextModels(nil) })
			manager := coreauth.NewManager(nil, nil, nil)
			var calls atomic.Int64
			manager.RegisterExecutor(webTextGatewayErrorExecutor{calls: &calls})
			auth := &coreauth.Auth{ID: "web-text-race-codex-" + tc.name, Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register: %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: "web-a"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)

			payload := []byte(`{"model":"web-a","previous_response_id":"resp_1","input":"` + webTextRaceBodyMarker)
			if tc.large {
				payload = append(payload, bytes.Repeat([]byte("x"), (1<<20)+4096)...)
			}
			payload = append(payload, `"}`...)
			split := len(payload) / 2
			// Bodies that are not read whole into memory at entry are spooled to disk.
			spooled := tc.large || tc.chunked

			logsDir := t.TempDir()
			logger := logging.NewFileRequestLogger(false, logsDir, "", 10)
			partsAfterSwitch := -1
			router := gin.New()
			router.Use(middleware.RequestLoggingMiddleware(logger))
			router.POST("/v1/responses", func(c *gin.Context) {
				body, errRead := io.ReadAll(c.Request.Body)
				if errRead != nil || !bytes.Equal(body, payload) {
					t.Errorf("handler body mismatch (err=%v, len=%d want %d)", errRead, len(body), len(payload))
				}
				// A reload that lands after the body was read (known-length bodies are
				// read by the middleware itself) still precedes routing.
				coreauth.SetCodexWebTextModels([]string{"web-a"})
				ctx := context.WithValue(context.Background(), "gin", c)
				if tc.stream {
					data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, "openai-response", "web-a", body, "")
					partsAfterSwitch = countRequestLogTempParts(t, logsDir)
					if data != nil {
						for range data {
						}
					}
					for errMsg := range errs {
						if errMsg != nil {
							handler.WriteErrorResponse(c, errMsg)
						}
					}
					return
				}
				var errMsg *interfaces.ErrorMessage
				if tc.count {
					_, _, errMsg = handler.ExecuteCountWithAuthManager(ctx, "openai-response", "web-a", body, "")
				} else {
					_, _, errMsg = handler.ExecuteWithAuthManager(ctx, "openai-response", "web-a", body, "")
				}
				partsAfterSwitch = countRequestLogTempParts(t, logsDir)
				if errMsg == nil {
					t.Errorf("expected a web gateway error")
					c.Status(http.StatusOK)
					return
				}
				handler.WriteErrorResponse(c, errMsg)
			})

			gated := &gatedBody{head: payload[:split], tail: payload[split:], reachedGap: make(chan struct{}), release: make(chan struct{})}
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", io.NopCloser(gated))
			request.Header.Set("Content-Type", "application/json")
			if tc.chunked {
				request.ContentLength = -1
			} else {
				request.ContentLength = int64(len(payload))
			}
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				router.ServeHTTP(response, request)
			}()
			<-gated.reachedGap
			// The middleware already classified the request and enabled body capture:
			// spooled bodies have a temp part on disk, in-memory captures do not.
			partsAtGap := countRequestLogTempParts(t, logsDir)
			wantPartsAtGap := 0
			if spooled {
				wantPartsAtGap = 1
			}
			if partsAtGap != wantPartsAtGap {
				t.Errorf("temp part dirs at the body gap = %d, want %d", partsAtGap, wantPartsAtGap)
			}
			// Publish the alias while the body read is paused, then resume.
			coreauth.SetCodexWebTextModels([]string{"web-a"})
			close(gated.release)
			<-done

			if got := calls.Load(); got != 0 {
				t.Fatalf("web executor calls = %d, want 0", got)
			}
			if response.Code != gatewayStatus {
				t.Fatalf("status = %d, want %d (body %s)", response.Code, gatewayStatus, response.Body.String())
			}
			// The config race leaves as the public model_unavailable error (spec §4.8).
			if !strings.Contains(response.Body.String(), `"code":"model_unavailable"`) {
				t.Fatalf("response body lacks model_unavailable: %s", response.Body.String())
			}
			assertNoWebTextSourceWords(t, response.Body.String())
			if partsAfterSwitch != 0 {
				t.Fatalf("temp part dirs after routing to the web line = %d, want 0", partsAfterSwitch)
			}
			if parts := countRequestLogTempParts(t, logsDir); parts != 0 {
				t.Fatalf("temp part dirs after the request = %d, want 0", parts)
			}
			logs := readRequestErrorLogs(t, logsDir)
			if len(logs) != 1 {
				t.Fatalf("error logs = %d, want 1", len(logs))
			}
			if bytes.Contains(logs[0], []byte(webTextRaceBodyMarker)) {
				t.Fatalf("error log contains the request body:\n%.2000s", logs[0])
			}
			if bytes.Contains(logs[0], []byte("previous_response_id")) {
				t.Fatalf("error log contains request or response body text:\n%.2000s", logs[0])
			}
			if !bytes.Contains(logs[0], []byte("/v1/responses")) || !bytes.Contains(logs[0], []byte("531")) {
				t.Fatalf("error log is missing metadata:\n%.2000s", logs[0])
			}
		})
	}
}

// TestWebTextAliasPublishedBeforeEntryStillExecutes checks that a request that
// entered with the alias already published (metadata only at entry) still runs
// on the web line.
func TestWebTextAliasPublishedBeforeEntryStillExecutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	coreauth.SetCodexWebTextModels([]string{"web-a"})
	t.Cleanup(func() { coreauth.SetCodexWebTextModels(nil) })
	for _, chunked := range []bool{false, true} {
		manager := coreauth.NewManager(nil, nil, nil)
		var calls atomic.Int64
		manager.RegisterExecutor(webTextGatewayErrorExecutor{calls: &calls})
		auth := &coreauth.Auth{ID: "web-text-entry-codex", Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register: %v", errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: "web-a"}})
		handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
		payload := []byte(`{"model":"web-a","input":"` + webTextRaceBodyMarker + `"}`)
		logsDir := t.TempDir()
		router := gin.New()
		router.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(false, logsDir, "", 10)))
		router.POST("/v1/responses", func(c *gin.Context) {
			body, _ := io.ReadAll(c.Request.Body)
			ctx := context.WithValue(context.Background(), "gin", c)
			_, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai-response", "web-a", body, "")
			if errMsg == nil {
				c.Status(http.StatusOK)
				return
			}
			handler.WriteErrorResponse(c, errMsg)
		})
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		if chunked {
			request.ContentLength = -1
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
		if calls.Load() != 1 || response.Code != 529 {
			t.Fatalf("chunked=%v: calls = %d status = %d, want 1 call and the executor status 529", chunked, calls.Load(), response.Code)
		}
		if parts := countRequestLogTempParts(t, logsDir); parts != 0 {
			t.Fatalf("chunked=%v: temp part dirs = %d, want 0", chunked, parts)
		}
	}
}
