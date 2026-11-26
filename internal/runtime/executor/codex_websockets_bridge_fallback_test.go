package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
)

// bridgeFallbackUpstream serves both transports on one address, as a credential's base_url
// does: upgrade requests run ws, other requests get an SSE stream (or postStatus).
type bridgeFallbackUpstream struct {
	server   *httptest.Server
	upgrades atomic.Int32
	posts    atomic.Int32
}

func newBridgeFallbackUpstream(t *testing.T, postStatus int, ws func(conn *websocket.Conn)) *bridgeFallbackUpstream {
	t.Helper()
	up := &bridgeFallbackUpstream{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	up.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			up.posts.Add(1)
			_, _ = new(bytes.Buffer).ReadFrom(r.Body)
			w.Header().Set("X-Upstream-Custom", "http")
			if postStatus != 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(postStatus)
				_, _ = w.Write([]byte(`{"error":{"message":"upstream failed","type":"server_error"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, frame := range []string{bridgeCreatedFrame, bridgeDeltaFrame, bridgeCompletedFrame} {
				_, _ = w.Write([]byte("event: " + gjson.Get(frame, "type").String() + "\ndata: " + frame + "\n\n"))
			}
			return
		}
		up.upgrades.Add(1)
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		ws(conn)
	}))
	t.Cleanup(up.server.Close)
	return up
}

func closeMessageTooBig(conn *websocket.Conn) {
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "message too big"), time.Now().Add(time.Second))
}

// readThenClose reads the request message, sends frames, then closes with 1009.
func readThenClose(frames ...string) func(*websocket.Conn) {
	return func(conn *websocket.Conn) {
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			return
		}
		for _, frame := range frames {
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
				return
			}
		}
		closeMessageTooBig(conn)
		// Wait for the client to go away instead of closing the TCP connection first.
		_, _, _ = conn.ReadMessage()
	}
}

func bridgeFallbackRequest(model string) cliproxyexecutor.Request {
	return cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"` + model + `","stream":true,"input":"hi"}`)}
}

func bridgeFallbackContext() (context.Context, *gin.Context) {
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(logging.WithRequestID(context.Background(), "req-fallback"), "gin", ginCtx)
	return ctx, ginCtx
}

func streamEventTypes(chunks [][]byte) []string {
	var types []string
	for _, chunk := range chunks {
		for _, line := range bytes.Split(chunk, []byte("\n")) {
			if bytes.HasPrefix(line, []byte("event: ")) {
				types = append(types, string(bytes.TrimPrefix(line, []byte("event: "))))
			}
		}
	}
	return types
}

func TestCodexWebsocketBridgeFallsBackToHTTPOnMessageTooBig(t *testing.T) {
	var responsesAPIFrames []string
	for i := 0; i < codexBootstrapMaxBufferedFrames+1; i++ {
		responsesAPIFrames = append(responsesAPIFrames, bridgeTimingFrame)
	}
	var blankFrames []string
	for i := 0; i < codexBootstrapMaxBufferedFrames+1; i++ {
		blankFrames = append(blankFrames, " ")
	}
	cases := []struct {
		name      string
		buffering bool
		frames    []string
	}{
		{name: "buffering off", buffering: false},
		{name: "buffering on", buffering: true},
		{name: "buffering on, bootstrap ends with nothing delivered", buffering: true, frames: responsesAPIFrames},
		{name: "buffering off, websocket-only frames first", buffering: false, frames: []string{bridgeRateLimitsFrame, bridgeTimingFrame}},
		{name: "buffering on, blank frames past the frame budget", buffering: true, frames: blankFrames},
		{name: "buffering off, blank frames past the frame budget", buffering: false, frames: blankFrames},
		{name: "buffering off, websocket-only frames past the frame budget", buffering: false, frames: responsesAPIFrames},
		{name: "buffering on, held response.created then websocket-only frames", buffering: true, frames: append([]string{bridgeCreatedFrame}, responsesAPIFrames...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newBridgeFallbackUpstream(t, 0, readThenClose(tc.frames...))
			cfg := bridgeTestConfig(100)
			cfg.Codex.StreamBootstrapBuffering = tc.buffering
			ctx, ginCtx := bridgeFallbackContext()

			result, errExec := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, bridgeTestOAuth(up.server.URL), bridgeFallbackRequest("gpt-6-luna"), bridgeTestOpts())
			if errExec != nil {
				t.Fatalf("ExecuteStream() error = %v", errExec)
			}
			chunks, errStream := collectBridgeChunks(t, result)
			if errStream != nil {
				t.Fatalf("stream error = %v", errStream)
			}
			if got := strings.Join(streamEventTypes(chunks), ","); got != "response.created,response.output_text.delta,response.completed" {
				t.Fatalf("event types = %s, want the HTTP stream once", got)
			}
			if result.Headers != nil {
				t.Fatalf("fallback returned response headers: %v", result.Headers)
			}
			if up.upgrades.Load() != 1 || up.posts.Load() != 1 {
				t.Fatalf("upgrades=%d posts=%d, want one of each", up.upgrades.Load(), up.posts.Load())
			}
			transports, _ := ginCtx.Get(logging.APIUpstreamTransportsContextKey)
			if got, _ := transports.([]string); strings.Join(got, ",") != "websocket,http" {
				t.Fatalf("recorded transports = %v, want websocket,http", transports)
			}
		})
	}
}

func TestCodexWebsocketBridgeDoesNotFallBackAfterDelivery(t *testing.T) {
	for _, buffering := range []bool{false, true} {
		t.Run("buffering="+map[bool]string{false: "off", true: "on"}[buffering], func(t *testing.T) {
			up := newBridgeFallbackUpstream(t, 0, readThenClose(bridgeCreatedFrame, bridgeDeltaFrame))
			cfg := bridgeTestConfig(100)
			cfg.Codex.StreamBootstrapBuffering = buffering
			ctx, ginCtx := bridgeFallbackContext()

			result, errExec := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, bridgeTestOAuth(up.server.URL), bridgeFallbackRequest("gpt-6-luna"), bridgeTestOpts())
			if errExec != nil {
				t.Fatalf("ExecuteStream() error = %v", errExec)
			}
			_, errStream := collectBridgeChunks(t, result)
			if !isCodexWebsocketMessageTooBig(errStream) {
				t.Fatalf("stream error = %v, want message too big", errStream)
			}
			if up.posts.Load() != 0 {
				t.Fatalf("posts = %d, want no HTTP fallback after delivery", up.posts.Load())
			}
			transports, _ := ginCtx.Get(logging.APIUpstreamTransportsContextKey)
			if got, _ := transports.([]string); strings.Join(got, ",") != "websocket" {
				t.Fatalf("recorded transports = %v, want websocket", transports)
			}
		})
	}
}

func TestCodexWebsocketBridgeFallsBackWhenSendFails(t *testing.T) {
	closeSent := make(chan struct{})
	testWebsocketWriteChunkHook = func(chunkIndex int, _ int) {
		if chunkIndex == 1 {
			select {
			case <-closeSent:
			case <-time.After(5 * time.Second):
			}
			// Let the session's reader record the close code before the next write.
			time.Sleep(200 * time.Millisecond)
		}
	}
	defer func() { testWebsocketWriteChunkHook = nil }()

	up := newBridgeFallbackUpstream(t, 0, func(conn *websocket.Conn) {
		conn.SetReadLimit(1024)
		// Exceeding the read limit makes the server send close 1009.
		_, _, _ = conn.ReadMessage()
		close(closeSent)
		// Drain the rest of the upload so closing the socket does not reset the connection
		// before the client has read the close frame.
		_, _ = io.Copy(io.Discard, conn.UnderlyingConn())
	})
	cfg := bridgeTestConfig(100)
	ctx, _ := bridgeFallbackContext()
	req := cliproxyexecutor.Request{Model: "gpt-6-luna", Payload: []byte(`{"model":"gpt-6-luna","stream":true,"input":"` + strings.Repeat("A", 256*1024) + `"}`)}

	result, errExec := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, bridgeTestOAuth(up.server.URL), req, bridgeTestOpts())
	if errExec != nil {
		t.Fatalf("ExecuteStream() error = %v", errExec)
	}
	if _, errStream := collectBridgeChunks(t, result); errStream != nil {
		t.Fatalf("stream error = %v", errStream)
	}
	if up.posts.Load() != 1 {
		t.Fatalf("posts = %d, want one HTTP fallback", up.posts.Load())
	}
}

func TestCodexWebsocketBridgeFallbackFailureIsReportedOnce(t *testing.T) {
	plugin := &captureBridgeUsagePlugin{records: make(chan usage.Record, 64)}
	usage.RegisterPlugin(plugin)
	const model = "gpt-fallback-failure"
	for _, buffering := range []bool{true, false} {
		t.Run("buffering="+map[bool]string{false: "off", true: "on"}[buffering], func(t *testing.T) {
			up := newBridgeFallbackUpstream(t, http.StatusInternalServerError, readThenClose())
			cfg := bridgeTestConfig(100)
			cfg.Codex.StreamBootstrapBuffering = buffering
			ctx, _ := bridgeFallbackContext()

			result, errExec := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, bridgeTestOAuth(up.server.URL), bridgeFallbackRequest(model), bridgeTestOpts())
			if errExec == nil {
				_, errExec = collectBridgeChunks(t, result)
			}
			if errExec == nil || isCodexWebsocketMessageTooBig(errExec) {
				t.Fatalf("error = %v, want the HTTP failure", errExec)
			}
			if up.posts.Load() != 1 {
				t.Fatalf("posts = %d, want one", up.posts.Load())
			}
			records := collectBridgeUsage(t, plugin.records, model, 1)
			if !records[0].Failed {
				t.Fatalf("usage record = %+v, want a failure", records[0])
			}
			select {
			case record := <-plugin.records:
				if record.Model == model {
					t.Fatalf("second usage record %+v, want exactly one", record)
				}
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

func TestCodexWebsocketBridgeCanceledBeforeMessageTooBigDoesNotFallBack(t *testing.T) {
	requestRead := make(chan struct{})
	release := make(chan struct{})
	up := newBridgeFallbackUpstream(t, 0, func(conn *websocket.Conn) {
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			return
		}
		close(requestRead)
		<-release
		closeMessageTooBig(conn)
	})
	defer close(release)
	cfg := bridgeTestConfig(100)
	ctx, cancel := context.WithCancel(context.Background())
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx = context.WithValue(ctx, "gin", ginCtx)
	go func() {
		<-requestRead
		cancel()
	}()

	// After cancellation the stream either reports ctx.Err() or just closes (the existing send
	// races out<- against ctx.Done()); either way it must not fall back to HTTP.
	result, errExec := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, bridgeTestOAuth(up.server.URL), bridgeFallbackRequest("gpt-6-luna"), bridgeTestOpts())
	if errExec == nil {
		_, _ = collectBridgeChunks(t, result)
	}
	if up.posts.Load() != 0 {
		t.Fatalf("posts = %d, want no fallback after cancellation", up.posts.Load())
	}
}

func TestCodexWebsocketBridgeOverloadFirstFrameKeepsBufferingContract(t *testing.T) {
	rateLimitFrame := `{"type":"error","status":429,"error":{"type":"rate_limit_error","message":"slow down"}}`
	for _, frame := range []string{codexOverloadEvent, rateLimitFrame} {
		for _, buffering := range []bool{false, true} {
			testCodexWebsocketBridgeFirstFrameFailure(t, frame, buffering)
		}
	}
}

func testCodexWebsocketBridgeFirstFrameFailure(t *testing.T, frame string, buffering bool) {
	t.Helper()
	{
		t.Run(gjson.Get(frame, "error.type").String()+"/buffering="+map[bool]string{false: "off", true: "on"}[buffering], func(t *testing.T) {
			up := newBridgeUpstream(t, func([]byte) []string { return []string{frame} })
			cfg := bridgeTestConfig(100)
			cfg.Codex.StreamBootstrapBuffering = buffering
			result, errExec := NewCodexAutoExecutor(cfg).ExecuteStream(logging.WithRequestID(context.Background(), "req-overload"), bridgeTestOAuth(up.server.URL), bridgeFallbackRequest("gpt-6-luna"), bridgeTestOpts())
			if buffering {
				if errExec == nil {
					t.Fatal("buffered bootstrap overload should fail the attempt synchronously")
				}
				return
			}
			if errExec != nil {
				t.Fatalf("unbuffered bridge returned %v synchronously, want the failure in-stream", errExec)
			}
			if _, errStream := collectBridgeChunks(t, result); errStream == nil {
				t.Fatal("expected the overload failure in-stream")
			}
		})
	}
}

func TestCodexWebsocketBridgeUnbufferedReadErrorStaysInStream(t *testing.T) {
	up := newBridgeFallbackUpstream(t, 0, func(conn *websocket.Conn) {
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			return
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "boom"), time.Now().Add(time.Second))
		_, _, _ = conn.ReadMessage()
	})
	cfg := bridgeTestConfig(100)
	ctx, _ := bridgeFallbackContext()
	result, errExec := NewCodexAutoExecutor(cfg).ExecuteStream(ctx, bridgeTestOAuth(up.server.URL), bridgeFallbackRequest("gpt-6-luna"), bridgeTestOpts())
	if errExec != nil {
		t.Fatalf("ExecuteStream() error = %v, want the read error in-stream", errExec)
	}
	if _, errStream := collectBridgeChunks(t, result); errStream == nil {
		t.Fatal("expected the read error as a stream chunk")
	}
	if up.posts.Load() != 0 {
		t.Fatalf("posts = %d, want no fallback for a non-1009 close", up.posts.Load())
	}
}
