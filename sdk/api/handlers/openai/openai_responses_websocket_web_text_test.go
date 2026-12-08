package openai

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	"github.com/tidwall/gjson"
)

// wsLocalTerminalTestError mimics webtext.GatewayError.
type wsLocalTerminalTestError struct {
	status int
	code   string
}

func (e wsLocalTerminalTestError) Error() string {
	return fmt.Sprintf(`{"error":{"message":"web-text models are not available over websocket","type":"invalid_request_error","code":%q}}`, e.code)
}
func (e wsLocalTerminalTestError) StatusCode() int       { return e.status }
func (e wsLocalTerminalTestError) IsRequestScoped() bool { return true }
func (e wsLocalTerminalTestError) IsLocalTerminal() bool { return true }

func TestIsResponsesWebsocketCompletionEventAcceptsIncomplete(t *testing.T) {
	cases := map[string]bool{
		"response.completed":  true,
		"response.incomplete": true,
		"response.done":       true,
		"response.failed":     false,
		"response.created":    false,
		"error":               false,
		"":                    false,
	}
	for eventType, want := range cases {
		if got := isResponsesWebsocketCompletionEvent(eventType); got != want {
			t.Errorf("isResponsesWebsocketCompletionEvent(%q) = %v, want %v", eventType, got, want)
		}
	}
}

func TestShouldExposeResponsesLocalTerminalError(t *testing.T) {
	cases := []struct {
		name   string
		errMsg *interfaces.ErrorMessage
		expose bool
		replay bool
	}{
		{"local 529", &interfaces.ErrorMessage{StatusCode: 529, Error: wsLocalTerminalTestError{status: 529, code: "unsupported_transport"}}, true, false},
		{"local 401", &interfaces.ErrorMessage{StatusCode: http.StatusUnauthorized, Error: wsLocalTerminalTestError{status: http.StatusUnauthorized, code: "unsupported_transport"}}, true, false},
		{"wrapped local 429", &interfaces.ErrorMessage{StatusCode: http.StatusTooManyRequests, Error: fmt.Errorf("execute: %w", wsLocalTerminalTestError{status: http.StatusTooManyRequests, code: "x"})}, true, false},
		{"upstream 429", &interfaces.ErrorMessage{StatusCode: http.StatusTooManyRequests, Error: errors.New("usage limit reached")}, false, true},
		{"upstream 401", &interfaces.ErrorMessage{StatusCode: http.StatusUnauthorized, Error: errors.New("invalid token")}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldExposeResponsesUpstreamError(tc.errMsg); got != tc.expose {
				t.Fatalf("shouldExposeResponsesUpstreamError = %v, want %v", got, tc.expose)
			}
			if got := shouldReplayResponsesWebsocketPinnedAuthFailure(tc.errMsg); got != tc.replay {
				t.Fatalf("shouldReplayResponsesWebsocketPinnedAuthFailure = %v, want %v", got, tc.replay)
			}
		})
	}
}

// runForwardResponsesWebsocket serves one forwardResponsesWebsocket turn on a
// real websocket and returns the client connection plus the forward results.
func runForwardResponsesWebsocket(t *testing.T, payloads [][]byte, errMsg *interfaces.ErrorMessage, afterForward func(*websocket.Conn)) (*websocket.Conn, chan error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	serverErrCh := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if err != nil {
			serverErrCh <- err
			return
		}
		defer func() { _ = conn.Close() }()
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = r

		data := make(chan []byte, len(payloads))
		errCh := make(chan *interfaces.ErrorMessage, 1)
		for _, payload := range payloads {
			data <- payload
		}
		if errMsg != nil {
			errCh <- errMsg
		} else {
			close(data)
			close(errCh)
		}
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
		_, completedID, _, gotErrMsg, errForward := h.forwardResponsesWebsocket(
			ctx,
			newResponsesWebsocketWriter(conn),
			func(...interface{}) {},
			data,
			errCh,
			newInMemoryWebsocketTimelineLog(),
			"session-web-text",
		)
		if errMsg != nil {
			if gotErrMsg == nil || !errors.Is(errForward, websocket.ErrCloseSent) {
				serverErrCh <- fmt.Errorf("forward = (%v, %v), want terminal error", gotErrMsg, errForward)
				return
			}
			serverErrCh <- nil
			return
		}
		if errForward != nil || gotErrMsg != nil {
			serverErrCh <- fmt.Errorf("forward = (%v, %v), want clean turn end", gotErrMsg, errForward)
			return
		}
		if completedID != "resp-inc" {
			serverErrCh <- fmt.Errorf("completed response id = %q, want resp-inc", completedID)
			return
		}
		if afterForward != nil {
			afterForward(conn)
		}
		serverErrCh <- nil
	}))
	t.Cleanup(server.Close)

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, serverErrCh
}

func TestForwardResponsesWebsocketIncompleteEndsTurnAndKeepsConnection(t *testing.T) {
	incomplete := []byte(`{"type":"response.incomplete","response":{"id":"resp-inc","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","id":"out-1"}]}}`)
	nextTurn := []byte(`{"type":"response.created","response":{"id":"resp-next"}}`)
	conn, serverErrCh := runForwardResponsesWebsocket(t, [][]byte{incomplete}, nil, func(conn *websocket.Conn) {
		// The connection must still be usable for the next turn.
		_ = conn.WriteMessage(websocket.TextMessage, nextTurn)
	})

	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read incomplete: %v", err)
	}
	if got := gjson.GetBytes(payload, "type").String(); got != "response.incomplete" {
		t.Fatalf("first frame type = %q, want response.incomplete", got)
	}
	_, payload, err = conn.ReadMessage()
	if err != nil {
		t.Fatalf("connection closed after response.incomplete: %v", err)
	}
	if got := gjson.GetBytes(payload, "response.id").String(); got != "resp-next" {
		t.Fatalf("next frame = %s, want the next turn", payload)
	}
	if errServer := <-serverErrCh; errServer != nil {
		t.Fatal(errServer)
	}
}

func TestForwardResponsesWebsocketLocalTerminalErrorFrame(t *testing.T) {
	errMsg := &interfaces.ErrorMessage{StatusCode: 529, Error: wsLocalTerminalTestError{status: 529, code: "unsupported_transport"}}
	conn, serverErrCh := runForwardResponsesWebsocket(t, nil, errMsg, nil)

	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read error frame: %v", err)
	}
	if got := gjson.GetBytes(payload, "type").String(); got != wsEventTypeError {
		t.Fatalf("frame type = %q, want error; payload=%s", got, payload)
	}
	if got := gjson.GetBytes(payload, "status").Int(); got != 529 {
		t.Fatalf("frame status = %d, want 529; payload=%s", got, payload)
	}
	if got := gjson.GetBytes(payload, "error.code").String(); got != "unsupported_transport" {
		t.Fatalf("frame error.code = %q, want unsupported_transport; payload=%s", got, payload)
	}
	if errServer := <-serverErrCh; errServer != nil {
		t.Fatal(errServer)
	}
}

func TestForwardResponsesWebsocketUpstream429StaysSilent(t *testing.T) {
	errMsg := &interfaces.ErrorMessage{StatusCode: http.StatusTooManyRequests, Error: errors.New("usage limit reached")}
	conn, serverErrCh := runForwardResponsesWebsocket(t, nil, errMsg, nil)

	messageType, payload, err := conn.ReadMessage()
	if err == nil {
		t.Fatalf("upstream 429 produced a frame (type %d): %s", messageType, payload)
	}
	if errServer := <-serverErrCh; errServer != nil {
		t.Fatal(errServer)
	}
}
