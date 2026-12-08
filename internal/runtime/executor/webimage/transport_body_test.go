package webimage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// trackingBody is a large error body that records Close.
type trackingBody struct {
	io.Reader
	closed *atomic.Bool
}

func (b *trackingBody) Close() error {
	b.closed.Store(true)
	return nil
}

// errorBodyTransport replaces the body of the response for path with a
// tracking body larger than the upstream error cap.
type errorBodyTransport struct {
	base   http.RoundTripper
	path   string
	closed atomic.Bool
}

func (t *errorBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || req.URL.Path != t.path {
		return resp, err
	}
	_ = resp.Body.Close()
	big := `{"detail":{"code":"some_code"}}` + strings.Repeat(" ", 2*maxUpstreamErrorBodyBytes)
	resp.Body = &trackingBody{Reader: strings.NewReader(big), closed: &t.closed}
	return resp, nil
}

func TestUpstreamErrorClosesOriginalBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts textServerOptions
		path string
	}{
		{"prepare", textServerOptions{prepareStatus: http.StatusBadRequest, prepareBody: "x"}, "/backend-api/f/conversation/prepare"},
		{"conversation", textServerOptions{conversationStatus: http.StatusBadRequest, conversationBody: "x"}, "/backend-api/f/conversation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newTextTestServer(t, tc.opts)
			executor := newTextTestExecutor(t, server.URL)
			session, errSession := executor.sessions.Get(testTextCredentials())
			if errSession != nil {
				t.Fatal(errSession)
			}
			base := session.Client.Transport
			if base == nil {
				base = http.DefaultTransport
			}
			tracker := &errorBodyTransport{base: base, path: tc.path}
			session.Client.Transport = tracker

			_, errOpen := executor.OpenConversation(context.Background(), testTextCredentials(), testConversationRequest())
			var upstream *UpstreamError
			if !errors.As(errOpen, &upstream) || upstream.Code != "some_code" {
				t.Fatalf("error = %v", errOpen)
			}
			if !tracker.closed.Load() {
				t.Fatal("original error body was not closed")
			}
		})
	}
}
