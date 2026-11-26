package logging

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInferUpstreamTransportUsesRecordedTransports(t *testing.T) {
	apiResponse := []byte(`{"error":{"message":"upstream websocket message too big"}}`)
	cases := []struct {
		name     string
		timeline string
		want     string
	}{
		{name: "websocket only", timeline: UpstreamTransportsLinePrefix + "websocket\n\nTimestamp: x", want: "websocket"},
		{name: "websocket then http", timeline: UpstreamTransportsLinePrefix + "websocket,http\n\n", want: "websocket+http"},
		{name: "http then websocket", timeline: UpstreamTransportsLinePrefix + "http,websocket\n\n", want: "websocket+http"},
		{name: "line inside the body is ignored", timeline: "Timestamp: x\nBody:\n" + UpstreamTransportsLinePrefix + "websocket\n", want: "websocket+http"},
		{name: "no transports line", timeline: "", want: "http"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inferUpstreamTransport(nil, nil, apiResponse, nil, []byte(tc.timeline), nil, nil); got != tc.want {
				t.Fatalf("inferUpstreamTransport() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestForcedErrorLogReportsRecordedTransports(t *testing.T) {
	logsDir := t.TempDir()
	logger := NewFileRequestLogger(false, logsDir, "", 0)
	errLog := logger.LogRequestWithOptions(
		"/v1/responses",
		http.MethodPost,
		map[string][]string{"Content-Type": {"application/json"}},
		[]byte(`{"model":"gpt-6-luna"}`),
		http.StatusRequestEntityTooLarge,
		map[string][]string{"Content-Type": {"application/json"}},
		[]byte(`{"error":{}}`),
		nil,
		nil,
		[]byte(`{"error":{"message":"upstream websocket message too big"}}`),
		[]byte(UpstreamTransportsLinePrefix+"websocket,http\n\n"),
		nil,
		true,
		"req-transport",
		time.Now(),
		time.Now(),
	)
	if errLog != nil {
		t.Fatalf("LogRequestWithOptions error: %v", errLog)
	}
	matches, _ := filepath.Glob(filepath.Join(logsDir, "*.log"))
	if len(matches) != 1 {
		t.Fatalf("log files = %v, want one", matches)
	}
	raw, errRead := os.ReadFile(matches[0])
	if errRead != nil {
		t.Fatalf("read log: %v", errRead)
	}
	if !strings.Contains(string(raw), "Upstream Transport: websocket+http\n") {
		t.Fatalf("log does not report websocket+http:\n%s", raw)
	}
}
