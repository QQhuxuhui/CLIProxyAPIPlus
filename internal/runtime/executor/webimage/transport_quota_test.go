package webimage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const hourlyCapBody = `{"detail":"You've reached our limit of messages per hour. Please try again later."}`

func TestOpenConversationHourlyCapDetection(t *testing.T) {
	cases := []struct {
		name    string
		opts    textServerOptions
		stage   string
		wantCap bool
	}{
		{name: "prepare 429 with detail", opts: textServerOptions{prepareStatus: http.StatusTooManyRequests, prepareBody: hourlyCapBody}, stage: "prepare", wantCap: true},
		{name: "prepare 429 without detail", opts: textServerOptions{prepareStatus: http.StatusTooManyRequests, prepareBody: `{"detail":"slow down"}`}, stage: "prepare"},
		{name: "conversation 429 with detail", opts: textServerOptions{conversationStatus: http.StatusTooManyRequests, conversationBody: hourlyCapBody}, stage: "conversation", wantCap: true},
		{name: "conversation 429 upper case", opts: textServerOptions{conversationStatus: http.StatusTooManyRequests, conversationBody: `{"detail":"LIMIT OF MESSAGES PER HOUR"}`}, stage: "conversation", wantCap: true},
		{name: "conversation 429 without detail", opts: textServerOptions{conversationStatus: http.StatusTooManyRequests, conversationBody: `{"error":"rate limited"}`}, stage: "conversation"},
		{name: "conversation 429 object detail", opts: textServerOptions{conversationStatus: http.StatusTooManyRequests, conversationBody: `{"detail":{"message":"limit of messages per hour"}}`}, stage: "conversation"},
		{name: "conversation 429 non json", opts: textServerOptions{conversationStatus: http.StatusTooManyRequests, conversationBody: `limit of messages per hour`}, stage: "conversation"},
		{name: "conversation 403 with detail", opts: textServerOptions{conversationStatus: http.StatusForbidden, conversationBody: hourlyCapBody}, stage: "conversation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newTextTestServer(t, tc.opts)
			executor := newTextTestExecutor(t, server.URL)
			_, errOpen := executor.OpenConversation(context.Background(), testTextCredentials(), testConversationRequest())
			var upstream *UpstreamError
			if !errors.As(errOpen, &upstream) {
				t.Fatalf("error = %T %v, want *UpstreamError", errOpen, errOpen)
			}
			if upstream.Stage != tc.stage || upstream.HourlyCap != tc.wantCap {
				t.Fatalf("upstream stage=%q hourlyCap=%v, want stage=%q hourlyCap=%v", upstream.Stage, upstream.HourlyCap, tc.stage, tc.wantCap)
			}
			if tc.wantCap && upstream.StatusCode() != http.StatusTooManyRequests {
				t.Fatalf("StatusCode() = %d, want 429", upstream.StatusCode())
			}
		})
	}
}

func newInitTestServer(t *testing.T, status int, body string) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, `<!doctype html><title>ChatGPT</title>`)
		case "/backend-api/conversation/init":
			if r.Method != http.MethodPost {
				t.Errorf("init method = %s", r.Method)
			}
			var decoded map[string]any
			_ = json.NewDecoder(r.Body).Decode(&decoded)
			bodies = append(bodies, decoded)
			if status != http.StatusOK {
				w.WriteHeader(status)
			}
			_, _ = io.WriteString(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, &bodies
}

func TestFetchConversationInitReturnsBody(t *testing.T) {
	const initBody = `{"blocked_features":[],"limits_progress":[]}`
	server, bodies := newInitTestServer(t, http.StatusOK, initBody)
	executor := newTextTestExecutor(t, server.URL)
	data, errFetch := executor.FetchConversationInit(context.Background(), testTextCredentials())
	if errFetch != nil {
		t.Fatalf("FetchConversationInit() error = %v", errFetch)
	}
	if string(data) != initBody {
		t.Fatalf("body = %q", data)
	}
	if len(*bodies) != 1 {
		t.Fatalf("init calls = %d", len(*bodies))
	}
	sent := (*bodies)[0]
	if sent["timezone_offset_min"] != float64(-480) || sent["gizmo_id"] != nil || sent["conversation_id"] != nil {
		t.Fatalf("init body = %v", sent)
	}
	if _, ok := sent["requested_default_model"]; !ok {
		t.Fatalf("init body lacks requested_default_model: %v", sent)
	}
}

func TestFetchConversationInitUnauthorized(t *testing.T) {
	server, _ := newInitTestServer(t, http.StatusUnauthorized, `{"detail":"token expired"}`)
	executor := newTextTestExecutor(t, server.URL)
	_, errFetch := executor.FetchConversationInit(context.Background(), testTextCredentials())
	var upstream *UpstreamError
	if !errors.As(errFetch, &upstream) {
		t.Fatalf("error = %T %v, want *UpstreamError", errFetch, errFetch)
	}
	if upstream.Stage != "init" || upstream.Status != http.StatusUnauthorized || upstream.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("upstream = %+v", upstream)
	}
}

func TestParseConversationInit(t *testing.T) {
	sendReset := time.Date(2026, 12, 9, 2, 11, 25, 956580000, time.UTC)
	imageReset := time.Date(2026, 12, 10, 1, 20, 12, 214500000, time.UTC)
	const imageProgress = `"limits_progress":[{"feature_name":"deep_research","remaining":5},{"feature_name":"image_gen","remaining":10,"reset_after":"2026-12-10T01:20:12.214500+00:00"}]`

	cases := []struct {
		name         string
		body         string
		wantErr      error
		wantAnyErr   bool
		wantBlocked  bool
		wantReset    time.Time
		wantImageGen *int
	}{
		{
			name:         "valid blocked",
			body:         `{"blocked_features":[{"name":"send","resets_after":"2026-12-09T02:11:25.956580+00:00","extra":1}],` + imageProgress + `,"unknown":true}`,
			wantBlocked:  true,
			wantReset:    sendReset,
			wantImageGen: intPtr(10),
		},
		{name: "empty array", body: `{"blocked_features":[],` + imageProgress + `}`, wantImageGen: intPtr(10)},
		{name: "other feature only", body: `{"blocked_features":[{"name":"image_gen","resets_after":"2026-12-09T02:11:25Z"}]}`},
		{name: "missing blocked_features", body: `{` + imageProgress + `}`, wantErr: ErrInitPartial, wantImageGen: intPtr(10)},
		{name: "null blocked_features", body: `{"blocked_features":null}`, wantErr: ErrInitPartial},
		{name: "wrong type blocked_features", body: `{"blocked_features":{"name":"send"}}`, wantErr: ErrInitPartial},
		{name: "wrong element type", body: `{"blocked_features":["send"]}`, wantErr: ErrInitPartial},
		{name: "send without resets_after", body: `{"blocked_features":[{"name":"send"}]}`, wantErr: ErrInitPartial, wantBlocked: true},
		{name: "send invalid resets_after", body: `{"blocked_features":[{"name":"send","resets_after":"soon"}]}`, wantErr: ErrInitPartial, wantBlocked: true},
		{name: "send numeric resets_after", body: `{"blocked_features":[{"name":"send","resets_after":123}]}`, wantErr: ErrInitPartial, wantBlocked: true},
		{name: "invalid json", body: `{"blocked_features":[`, wantAnyErr: true},
		{name: "json array", body: `[]`, wantAnyErr: true},
		{name: "json null", body: `null`, wantAnyErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, errParse := ParseConversationInit([]byte(tc.body))
			switch {
			case tc.wantAnyErr:
				if errParse == nil || errors.Is(errParse, ErrInitPartial) {
					t.Fatalf("error = %v, want decode error", errParse)
				}
				return
			case tc.wantErr != nil:
				if !errors.Is(errParse, tc.wantErr) {
					t.Fatalf("error = %v, want %v", errParse, tc.wantErr)
				}
			default:
				if errParse != nil {
					t.Fatalf("error = %v", errParse)
				}
			}
			if info.SendBlocked != tc.wantBlocked || !info.SendResetsAfter.Equal(tc.wantReset) {
				t.Fatalf("send = %v %v, want %v %v", info.SendBlocked, info.SendResetsAfter, tc.wantBlocked, tc.wantReset)
			}
			if (info.ImageGenRemaining == nil) != (tc.wantImageGen == nil) ||
				(info.ImageGenRemaining != nil && *info.ImageGenRemaining != *tc.wantImageGen) {
				t.Fatalf("image_gen remaining = %v, want %v", info.ImageGenRemaining, tc.wantImageGen)
			}
			if tc.wantImageGen != nil && !info.ImageGenResetAfter.Equal(imageReset) {
				t.Fatalf("image_gen reset = %v, want %v", info.ImageGenResetAfter, imageReset)
			}
		})
	}
}

func intPtr(value int) *int { return &value }
