package webtext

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
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	_ "github.com/router-for-me/CLIProxyAPI/v7/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

const testAlias = "gpt-6-web"

// fakeReply is one scripted /f/conversation response.
type fakeReply struct {
	status int
	body   string // SSE text, or the error body when status != 200
	// hold, when set, writes the first line, then waits until it is closed
	// (or the client goes away) before writing the rest.
	hold chan struct{}
	// drop closes the connection after reading the request, before any
	// response headers.
	drop bool
}

type fakeWeb struct {
	t      *testing.T
	server *httptest.Server

	mu         sync.Mutex
	convCalls  int
	convModels []string
	convBodies []map[string]any
	replies    []fakeReply
	reply      func(call int, model string) fakeReply
	modelsBody string
	started    chan struct{}
	// prepareStatus, when set, returns the status of the n-th (0-based)
	// conversation prepare request; 0 or 200 answers normally.
	prepareStatus func(call int) int
	prepCalls     int
	// extra, when set, handles a request before the built-in routes and
	// reports whether it did.
	extra func(w http.ResponseWriter, r *http.Request) bool
}

func newFakeWeb(t *testing.T) *fakeWeb {
	t.Helper()
	f := &fakeWeb{t: t, modelsBody: `{"models":[{"slug":"gpt-6-t-mini"}]}`, started: make(chan struct{}, 16)}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeWeb) handle(w http.ResponseWriter, r *http.Request) {
	if f.extra != nil && f.extra(w, r) {
		return
	}
	switch r.URL.Path {
	case "/":
		_, _ = io.WriteString(w, `<!doctype html><title>ChatGPT</title>`)
	case "/backend-api/sentinel/chat-requirements/prepare":
		_, _ = io.WriteString(w, `{"prepare_token":"prepare-token","proofofwork":{"required":false},"turnstile":{"required":false}}`)
	case "/backend-api/sentinel/chat-requirements/finalize":
		_, _ = io.WriteString(w, `{"token":"final-requirements-token"}`)
	case "/backend-api/f/conversation/prepare":
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		prep := f.prepCalls
		f.prepCalls++
		status := 0
		if f.prepareStatus != nil {
			status = f.prepareStatus(prep)
		}
		f.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"detail":"unavailable"}`)
			return
		}
		w.Header().Set("X-Conduit-Token", "conduit")
		_, _ = io.WriteString(w, `{}`)
	case "/backend-api/f/conversation":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		model, _ := body["model"].(string)
		f.mu.Lock()
		call := f.convCalls
		f.convCalls++
		f.convModels = append(f.convModels, model)
		f.convBodies = append(f.convBodies, body)
		var rep fakeReply
		switch {
		case f.reply != nil:
			rep = f.reply(call, model)
		case call < len(f.replies):
			rep = f.replies[call]
		case len(f.replies) > 0:
			rep = f.replies[len(f.replies)-1]
		default:
			rep = fakeReply{body: sseBody(assistantMsg("m1", "Hello world", model))}
		}
		f.mu.Unlock()
		f.started <- struct{}{}
		if rep.drop {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, errHijack := hj.Hijack(); errHijack == nil {
					_ = conn.Close()
					return
				}
			}
			panic(http.ErrAbortHandler)
		}
		if rep.status != 0 && rep.status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rep.status)
			_, _ = io.WriteString(w, rep.body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if rep.hold != nil {
			first, rest, _ := strings.Cut(rep.body, "\n\n")
			_, _ = io.WriteString(w, first+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-rep.hold:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, rest)
			return
		}
		_, _ = io.WriteString(w, rep.body)
	case "/backend-api/models":
		f.mu.Lock()
		body := f.modelsBody
		f.mu.Unlock()
		_, _ = io.WriteString(w, body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeWeb) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.convCalls
}

func (f *fakeWeb) models() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.convModels...)
}

func (f *fakeWeb) lastBody() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.convBodies) == 0 {
		return nil
	}
	return f.convBodies[len(f.convBodies)-1]
}

// sseBody renders SSE lines followed by [DONE].
func sseBody(lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteString("\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func testBrowserVector() webimage.BrowserVector {
	return webimage.BrowserVector{
		1920, "Sun Aug 16 2026 22:00:00 GMT+0800 (China Standard Time)", 4294705152, 0, "Mozilla/5.0 test",
		"https://chatgpt.com/sentinel/sdk.js", "build-test", "zh-CN", "zh-CN,zh", 0, "vendor−function", "body", "window",
		1234.5, "00000000-0000-4000-8000-000000000001", "", 8, 1700000000000, 0, 0, 0, 0, 0, 0, 0,
	}
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// resetForTest clears the package state and installs a controllable clock.
func resetForTest(t *testing.T) *testClock {
	t.Helper()
	clock := &testClock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	prevNow := nowFunc
	nowFunc = clock.Now
	state.mu.Lock()
	state.aliases = map[string]*aliasState{}
	state.order = nil
	state.catalog = map[string]catalogEntry{}
	state.lastAttempt, state.lastSuccess, state.lastError, state.inactiveReason = time.Time{}, time.Time{}, "", ""
	state.cfg = config.WebTextConfig{}
	state.mu.Unlock()
	slots.mu.Lock()
	slots.counts = map[string]int{}
	slots.mu.Unlock()
	t.Cleanup(func() { nowFunc = prevNow })
	return clock
}

// singleToolCall is the explicit parallel-tool-calls false of the test
// configs.
var singleToolCall = false

func webTextConfig(candidates ...config.WebTextCandidate) config.WebTextConfig {
	cfg := config.WebTextConfig{
		Enabled:                  true,
		ErrorStatus:              529,
		DiscoveryInterval:        "30m",
		MaxConcurrencyPerAccount: 2,
		// The <tool_call> protocol tests pin tool_call; ACTION tests set it.
		// They pin parallel-tool-calls off (one call per reply); the
		// default (on) is covered by parallel_actions_test.go.
		Models: []config.WebTextModel{{Alias: testAlias, Candidates: candidates, ToolProtocol: toolProtocolToolCall, ParallelToolCalls: &singleToolCall}},
	}
	return cfg
}

type harness struct {
	web   *fakeWeb
	cfg   *config.Config
	img   *webimage.Executor
	exec  *Executor
	auth  *cliproxyauth.Auth
	clock *testClock
}

func newHarness(t *testing.T, wt config.WebTextConfig) *harness {
	t.Helper()
	clock := resetForTest(t)
	web := newFakeWeb(t)
	cfg := &config.Config{}
	cfg.SetWebImageDefaults()
	cfg.WebText = wt
	img := webimage.NewExecutor(cfg, webimage.WithBaseURL(web.server.URL), webimage.WithBrowserVectorFactory(func(*webimage.Session) webimage.BrowserVector {
		return testBrowserVector()
	}))
	t.Cleanup(img.Close)
	SetEffectiveAliases(wt, []string{testAlias})
	return &harness{
		web:   web,
		cfg:   cfg,
		img:   img,
		exec:  New(cfg, img),
		clock: clock,
		auth: &cliproxyauth.Auth{ID: "auth-1", Provider: "codex", Metadata: map[string]any{
			"access_token": "oauth-token", "account_id": "acc-1",
		}},
	}
}

func (h *harness) request(source sdktranslator.Format, payload string, stream bool) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	req := cliproxyexecutor.Request{Model: testAlias, Payload: []byte(payload), Format: source}
	opts := cliproxyexecutor.Options{Stream: stream, SourceFormat: source, OriginalRequest: []byte(payload)}
	return req, opts
}

func (h *harness) execute(t *testing.T, source sdktranslator.Format, payload string) (cliproxyexecutor.Response, error) {
	t.Helper()
	req, opts := h.request(source, payload, false)
	return h.exec.Execute(context.Background(), h.auth, req, opts)
}

// stream runs ExecuteStream and collects every chunk; the function error is returned as is.
func (h *harness) stream(t *testing.T, source sdktranslator.Format, payload string) (string, error, *cliproxyexecutor.StreamResult) {
	t.Helper()
	req, opts := h.request(source, payload, true)
	result, err := h.exec.ExecuteStream(context.Background(), h.auth, req, opts)
	if err != nil {
		return "", err, nil
	}
	var b strings.Builder
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		b.Write(chunk.Payload)
		b.WriteString("\n")
	}
	if streamErr != nil {
		return b.String(), &inStreamError{streamErr}, result
	}
	return b.String(), nil, result
}

type inStreamError struct{ err error }

func (e *inStreamError) Error() string { return "in-stream: " + e.err.Error() }
func (e *inStreamError) Unwrap() error { return e.err }

func gwCode(t *testing.T, err error) (string, int) {
	t.Helper()
	var gw *GatewayError
	if !errors.As(err, &gw) {
		t.Fatalf("error %v (%T) is not a GatewayError", err, err)
	}
	return gw.Code, gw.StatusCode()
}

// dataPayloads returns the JSON payloads of every line (with or without a "data:" prefix).
func dataPayloads(text string) []gjson.Result {
	var out []gjson.Result
	for _, line := range strings.Split(text, "\n") {
		data := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
		if data == "" || data == "[DONE]" || !gjson.Valid(data) {
			continue
		}
		out = append(out, gjson.Parse(data))
	}
	return out
}

const (
	chatHello      = `{"model":"gpt-6-web","messages":[{"role":"user","content":"Say hello"}]}`
	responsesHello = `{"model":"gpt-6-web","input":"Say hello"}`
	claudeHello    = `{"model":"gpt-6-web","max_tokens":1024,"messages":[{"role":"user","content":"Say hello"}]}`
	geminiHello    = `{"contents":[{"role":"user","parts":[{"text":"Say hello"}]}]}`
)

func defaultCandidate() config.WebTextCandidate {
	return config.WebTextCandidate{Model: "gpt-6-t-mini"}
}

func TestExecuteTextAnswerAllSources(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	cases := []struct {
		source  sdktranslator.Format
		payload string
		text    string // gjson path of the answer text
		model   string // gjson path of the model ("" = not checked)
	}{
		{sdktranslator.FormatOpenAI, chatHello, "choices.0.message.content", "model"},
		{sdktranslator.FormatOpenAIResponse, responsesHello, "output.0.content.0.text", "model"},
		{sdktranslator.FormatClaude, claudeHello, "content.0.text", "model"},
		{sdktranslator.FormatGemini, geminiHello, "candidates.0.content.parts.0.text", "modelVersion"},
	}
	for _, tc := range cases {
		t.Run(string(tc.source), func(t *testing.T) {
			resp, err := h.execute(t, tc.source, tc.payload)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if !resp.UsageEstimated {
				t.Fatal("UsageEstimated = false")
			}
			out := gjson.ParseBytes(resp.Payload)
			if got := out.Get(tc.text).String(); got != "Hello world" {
				t.Fatalf("text = %q, payload %s", got, resp.Payload)
			}
			if got := out.Get(tc.model).String(); got != testAlias {
				t.Fatalf("model = %q, payload %s", got, resp.Payload)
			}
			if tc.source == sdktranslator.FormatOpenAIResponse {
				if out.Get("usage.output_tokens_details.reasoning_tokens").Int() != 0 || out.Get("usage.input_tokens_details.cached_tokens").Int() != 0 {
					t.Fatalf("responses usage details must be zero: %s", resp.Payload)
				}
				if out.Get("usage.input_tokens").Int() <= 0 || out.Get("usage.output_tokens").Int() <= 0 {
					t.Fatalf("usage missing: %s", resp.Payload)
				}
			}
		})
	}
}

func TestExecuteStreamTextAnswerAllSources(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	cases := []struct {
		source  sdktranslator.Format
		payload string
		check   func(t *testing.T, text string)
	}{
		{sdktranslator.FormatOpenAI, chatHello, func(t *testing.T, text string) {
			var content strings.Builder
			finish := ""
			for _, p := range dataPayloads(text) {
				content.WriteString(p.Get("choices.0.delta.content").String())
				if f := p.Get("choices.0.finish_reason").String(); f != "" {
					finish = f
				}
				if m := p.Get("model").String(); m != "" && m != testAlias {
					t.Fatalf("model = %q", m)
				}
			}
			if content.String() != "Hello world" || finish != "stop" {
				t.Fatalf("content %q finish %q\n%s", content.String(), finish, text)
			}
		}},
		{sdktranslator.FormatOpenAIResponse, responsesHello, func(t *testing.T, text string) {
			var completed gjson.Result
			for _, p := range dataPayloads(text) {
				if p.Get("type").String() == "response.completed" {
					completed = p
				}
			}
			if completed.Get("response.output.0.content.0.text").String() != "Hello world" {
				t.Fatalf("completed output wrong:\n%s", text)
			}
			if completed.Get("response.model").String() != testAlias {
				t.Fatalf("model wrong: %s", completed.Raw)
			}
			if completed.Get("response.usage.total_tokens").Int() <= 0 || completed.Get("response.usage.output_tokens_details.reasoning_tokens").Int() != 0 {
				t.Fatalf("usage wrong: %s", completed.Get("response.usage").Raw)
			}
		}},
		{sdktranslator.FormatClaude, claudeHello, func(t *testing.T, text string) {
			var content strings.Builder
			var startInput, deltaInput int64 = -1, -1
			for _, p := range dataPayloads(text) {
				switch p.Get("type").String() {
				case "message_start":
					startInput = p.Get("message.usage.input_tokens").Int()
					if p.Get("message.model").String() != testAlias {
						t.Fatalf("model = %s", p.Raw)
					}
				case "content_block_delta":
					content.WriteString(p.Get("delta.text").String())
				case "message_delta":
					deltaInput = p.Get("usage.input_tokens").Int()
				}
			}
			if content.String() != "Hello world" {
				t.Fatalf("content %q\n%s", content.String(), text)
			}
			if startInput <= 0 || deltaInput != startInput {
				t.Fatalf("input tokens message_start=%d message_delta=%d", startInput, deltaInput)
			}
		}},
		{sdktranslator.FormatGemini, geminiHello, func(t *testing.T, text string) {
			var content strings.Builder
			for _, p := range dataPayloads(text) {
				content.WriteString(p.Get("candidates.0.content.parts.0.text").String())
			}
			if !strings.Contains(content.String(), "Hello world") {
				t.Fatalf("content %q\n%s", content.String(), text)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(string(tc.source), func(t *testing.T) {
			text, err, result := h.stream(t, tc.source, tc.payload)
			if err != nil {
				t.Fatalf("ExecuteStream: %v", err)
			}
			if !result.UsageEstimated {
				t.Fatal("UsageEstimated = false")
			}
			tc.check(t, text)
		})
	}
}

func TestClaudeInputTokensMatchCountTokens(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	payload := `{"model":"gpt-6-web","max_tokens":64,"tools":[{"name":"get_weather","description":"w","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],"messages":[{"role":"user","content":"weather?"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Paris"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"sunny"}]}]}`
	req, opts := h.request(sdktranslator.FormatClaude, payload, false)
	count, err := h.exec.CountTokens(context.Background(), h.auth, req, opts)
	if err != nil {
		t.Fatalf("CountTokens: %v", err)
	}
	want := gjson.GetBytes(count.Payload, "input_tokens").Int()
	if want <= 0 {
		t.Fatalf("count payload %s", count.Payload)
	}
	text, err, _ := h.stream(t, sdktranslator.FormatClaude, payload)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	for _, p := range dataPayloads(text) {
		if p.Get("type").String() == "message_start" && p.Get("message.usage.input_tokens").Int() != want {
			t.Fatalf("message_start input %d, CountTokens %d", p.Get("message.usage.input_tokens").Int(), want)
		}
		if p.Get("type").String() == "message_delta" && p.Get("usage.input_tokens").Int() != want {
			t.Fatalf("message_delta input %d, CountTokens %d", p.Get("usage.input_tokens").Int(), want)
		}
	}
	resp, err := h.execute(t, sdktranslator.FormatClaude, payload)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := gjson.GetBytes(resp.Payload, "usage.input_tokens").Int(); got != want {
		t.Fatalf("non-stream input %d, CountTokens %d", got, want)
	}
}

const chatWithTool = `{"model":"gpt-6-web","messages":[{"role":"user","content":"weather in Paris?"}],"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]}`

func toolCallReply(slug string) string {
	return sseBody(assistantMsg("m1", `<tool_call>{"name":"get_weather","arguments":{"city":"Paris"}}</tool_call>`, slug))
}

func TestToolCallRoundTripChat(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.replies = []fakeReply{
		{body: toolCallReply("gpt-6-t-mini")},
		{body: toolCallReply("gpt-6-t-mini")},
		{body: sseBody(assistantMsg("m2", "It is sunny in Paris.", "gpt-6-t-mini"))},
	}
	resp, err := h.execute(t, sdktranslator.FormatOpenAI, chatWithTool)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	out := gjson.ParseBytes(resp.Payload)
	if out.Get("choices.0.finish_reason").String() != "tool_calls" ||
		out.Get("choices.0.message.tool_calls.0.function.name").String() != "get_weather" ||
		gjson.Parse(out.Get("choices.0.message.tool_calls.0.function.arguments").String()).Get("city").String() != "Paris" {
		t.Fatalf("tool call missing: %s", resp.Payload)
	}

	text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, chatWithTool)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	name, finish := "", ""
	for _, p := range dataPayloads(text) {
		if n := p.Get("choices.0.delta.tool_calls.0.function.name").String(); n != "" {
			name = n
		}
		if f := p.Get("choices.0.finish_reason").String(); f != "" {
			finish = f
		}
	}
	if name != "get_weather" || finish != "tool_calls" {
		t.Fatalf("stream tool call name %q finish %q\n%s", name, finish, text)
	}

	callID := out.Get("choices.0.message.tool_calls.0.id").String()
	followUp := `{"model":"gpt-6-web","messages":[{"role":"user","content":"weather in Paris?"},{"role":"assistant","content":null,"tool_calls":[{"id":"` + callID + `","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},{"role":"tool","tool_call_id":"` + callID + `","content":"sunny"}],"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`
	resp, err = h.execute(t, sdktranslator.FormatOpenAI, followUp)
	if err != nil {
		t.Fatalf("follow-up: %v", err)
	}
	if got := gjson.GetBytes(resp.Payload, "choices.0.message.content").String(); got != "It is sunny in Paris." {
		t.Fatalf("follow-up answer %q", got)
	}
	raw, _ := json.Marshal(h.web.lastBody()["messages"])
	var sent strings.Builder
	for _, m := range gjson.ParseBytes(raw).Array() {
		sent.WriteString(m.Get("content.parts.0").String())
	}
	if !strings.Contains(sent.String(), `<tool_result name="get_weather" call_id="`+callID+`">sunny</tool_result>`) {
		t.Fatalf("tool result not sent upstream: %s", sent.String())
	}
}

func TestToolCallResponsesAndClaude(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.reply = func(int, string) fakeReply { return fakeReply{body: toolCallReply("gpt-6-t-mini")} }

	responses := `{"model":"gpt-6-web","input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responses)
	if err != nil {
		t.Fatalf("responses: %v", err)
	}
	item := gjson.GetBytes(resp.Payload, "output.0")
	if item.Get("type").String() != "function_call" || item.Get("name").String() != "get_weather" || !strings.HasPrefix(item.Get("call_id").String(), "call_") {
		t.Fatalf("responses output %s", resp.Payload)
	}

	claude := `{"model":"gpt-6-web","max_tokens":64,"messages":[{"role":"user","content":"weather?"}],"tools":[{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	resp, err = h.execute(t, sdktranslator.FormatClaude, claude)
	if err != nil {
		t.Fatalf("claude: %v", err)
	}
	out := gjson.ParseBytes(resp.Payload)
	if out.Get("stop_reason").String() != "tool_use" || out.Get("content.0.type").String() != "tool_use" || out.Get("content.0.name").String() != "get_weather" {
		t.Fatalf("claude output %s", resp.Payload)
	}
}

func TestChatFinishReasonLengthAndStop(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.reply = func(call int, _ string) fakeReply {
		if call < 2 {
			return fakeReply{body: sseBody(assistantMsg("m1", "one two three four five six seven eight nine ten", "gpt-6-t-mini"))}
		}
		return fakeReply{body: sseBody(assistantMsg("m1", `<tool_call>{"name":"get_weather","arguments":{"city":"Paris"}}</tool_call>after END tail`, "gpt-6-t-mini"))}
	}
	budget := `{"model":"gpt-6-web","max_tokens":2,"messages":[{"role":"user","content":"count"}]}`
	resp, err := h.execute(t, sdktranslator.FormatOpenAI, budget)
	if err != nil {
		t.Fatalf("budget: %v", err)
	}
	if got := gjson.GetBytes(resp.Payload, "choices.0.finish_reason").String(); got != "length" {
		t.Fatalf("finish_reason %q: %s", got, resp.Payload)
	}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, budget)
	if err != nil {
		t.Fatalf("budget stream: %v", err)
	}
	if !strings.Contains(text, `"finish_reason":"length"`) {
		t.Fatalf("stream finish_reason not length:\n%s", text)
	}

	stopReq := `{"model":"gpt-6-web","stop":"END","messages":[{"role":"user","content":"weather?"}],"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`
	resp, err = h.execute(t, sdktranslator.FormatOpenAI, stopReq)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	out := gjson.ParseBytes(resp.Payload)
	if out.Get("choices.0.finish_reason").String() != "stop" || out.Get("choices.0.message.tool_calls.0.function.name").String() != "get_weather" {
		t.Fatalf("stop after call: %s", resp.Payload)
	}
	if strings.Contains(out.Get("choices.0.message.content").String(), "tail") {
		t.Fatalf("text after stop delivered: %s", resp.Payload)
	}
	text, err, _ = h.stream(t, sdktranslator.FormatOpenAI, stopReq)
	if err != nil {
		t.Fatalf("stop stream: %v", err)
	}
	if !strings.Contains(text, `"finish_reason":"stop"`) || strings.Contains(text, `"finish_reason":"tool_calls"`) || !strings.Contains(text, "get_weather") {
		t.Fatalf("stream stop after call:\n%s", text)
	}
}

func TestPrecheckOverflowSkipsUpstream(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "gpt-6-t-mini", ContextLimitTokens: 5}))
	long := `{"model":"gpt-6-web","input":"` + strings.Repeat("word ", 50) + `"}`
	_, err := h.execute(t, sdktranslator.FormatOpenAIResponse, long)
	if code, status := gwCode(t, err); code != CodeContextLengthExceeded || status != 529 {
		t.Fatalf("got %s/%d", code, status)
	}
	_, err, _ = h.stream(t, sdktranslator.FormatOpenAIResponse, long)
	if code, status := gwCode(t, err); code != CodeContextLengthExceeded || status != 529 {
		t.Fatalf("stream got %s/%d", code, status)
	}
	if h.web.calls() != 0 {
		t.Fatalf("upstream conversation calls = %d", h.web.calls())
	}
}

func TestUpstreamLengthErrorAndEmptyResponse(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.replies = []fakeReply{
		{status: http.StatusBadRequest, body: `{"detail":{"code":"message_length_exceeds_limit","message":"too long"}}`},
		{body: sseBody()},
		{body: sseBody()},
	}
	_, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if code, status := gwCode(t, err); code != CodeContextLengthExceeded || status != 529 {
		t.Fatalf("length: %s/%d", code, status)
	}
	_, err = h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if code, status := gwCode(t, err); code != CodeEmptyResponse || status != 529 {
		t.Fatalf("empty: %s/%d", code, status)
	}
	_, err, _ = h.stream(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if code, _ := gwCode(t, err); code != CodeEmptyResponse {
		t.Fatalf("empty stream: %s", code)
	}
	var inStream *inStreamError
	if errors.As(err, &inStream) {
		t.Fatal("empty response must be returned before commit")
	}
}

func notFoundReply() fakeReply {
	return fakeReply{status: http.StatusNotFound, body: `{"detail":{"code":"model_not_found","message":"Model not found"}}`}
}

func TestCandidateFailoverAfterThreeNotFound(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-b"}))
	h.web.reply = func(_ int, model string) fakeReply {
		if model == "model-a" {
			return notFoundReply()
		}
		return fakeReply{body: sseBody(assistantMsg("m1", "from b", model))}
	}
	for i := 0; i < 3; i++ {
		_, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
		if code, status := gwCode(t, err); code != CodeCandidateUnavailable || status != http.StatusBadGateway {
			t.Fatalf("attempt %d: %s/%d", i, code, status)
		}
	}
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if err != nil {
		t.Fatalf("4th: %v", err)
	}
	if got := gjson.GetBytes(resp.Payload, "output.0.content.0.text").String(); got != "from b" {
		t.Fatalf("4th answer %q", got)
	}
	models := h.web.models()
	if strings.Join(models, ",") != "model-a,model-a,model-a,model-b" {
		t.Fatalf("models = %v", models)
	}
	snap := Snapshot()
	cand := snap.Aliases[0].Candidates[0]
	if cand.Available || cand.DisabledReason != ReasonNotFound || cand.NextProbeAt == nil {
		t.Fatalf("candidate a state %+v", cand)
	}
}

func TestModelMismatchDisablesAndProbes(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-b"}))
	slugA := "other-model"
	h.web.reply = func(_ int, model string) fakeReply {
		slug := model
		if model == "model-a" {
			slug = slugA
		}
		return fakeReply{body: sseBody(assistantMsg("m1", "answer", slug))}
	}
	for i := 0; i < 3; i++ {
		if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if snap := Snapshot(); snap.Aliases[0].Candidates[0].DisabledReason != ReasonModelMismatch || snap.Counters.ModelMismatch < 3 {
		t.Fatalf("not disabled for mismatch: %+v", snap)
	}
	// Discovery listing model-a does not restore it.
	h.web.modelsBody = `{"models":[{"slug":"model-a"},{"slug":"model-b"}]}`
	if err := RunDiscovery(context.Background(), CredentialsFor(h.cfg, h.auth), h.auth.ID); err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if last := h.web.models(); last[len(last)-1] != "model-b" {
		t.Fatalf("disabled candidate used: %v", last)
	}

	// Before the backoff expires nothing probes A.
	h.clock.Advance(probeBackoffInitial - time.Second)
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if last := h.web.models(); last[len(last)-1] != "model-b" {
		t.Fatalf("probe too early: %v", last)
	}
	// Probe with unknown slug: stays disabled, next probe after the same backoff.
	h.clock.Advance(2 * time.Second)
	slugA = ""
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if last := h.web.models(); last[len(last)-1] != "model-a" {
		t.Fatalf("expected probe on A: %v", last)
	}
	cand := Snapshot().Aliases[0].Candidates[0]
	if cand.Available || cand.NextProbeAt == nil || !cand.NextProbeAt.Equal(h.clock.Now().Add(probeBackoffInitial)) {
		t.Fatalf("unknown probe result changed state: %+v", cand)
	}
	// Mismatching probe doubles the backoff.
	h.clock.Advance(probeBackoffInitial)
	slugA = "other-model"
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	cand = Snapshot().Aliases[0].Candidates[0]
	if cand.Available || !cand.NextProbeAt.Equal(h.clock.Now().Add(2*probeBackoffInitial)) {
		t.Fatalf("failed probe backoff: %+v", cand)
	}
	// Consistent probe restores A.
	h.clock.Advance(2 * probeBackoffInitial)
	slugA = "model-a"
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if cand = Snapshot().Aliases[0].Candidates[0]; !cand.Available || cand.ConsecutiveFailures != 0 {
		t.Fatalf("probe success did not restore: %+v", cand)
	}
}

func TestUnknownSlugKeepsCandidateState(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}))
	slug := "other"
	h.web.reply = func(int, string) fakeReply { return fakeReply{body: sseBody(assistantMsg("m1", "x", slug))} }
	for i := 0; i < 2; i++ {
		if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
			t.Fatal(err)
		}
	}
	slug = ""
	before := Snapshot().Counters.ModelUnknown
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	snap := Snapshot()
	if snap.Aliases[0].Candidates[0].ConsecutiveFailures != 2 || snap.Counters.ModelUnknown != before+1 {
		t.Fatalf("unknown slug changed state: %+v", snap)
	}
	slug = "other"
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if Snapshot().Aliases[0].Candidates[0].DisabledReason != ReasonModelMismatch {
		t.Fatal("third mismatch after unknown should disable")
	}
}

// disableCandidate drives model-a into the disabled state with an expired backoff.
func disableCandidate(t *testing.T, h *harness) {
	t.Helper()
	h.web.reply = func(_ int, model string) fakeReply {
		if model == "model-a" {
			return notFoundReply()
		}
		return fakeReply{body: sseBody(assistantMsg("m1", "b", model))}
	}
	for i := 0; i < 3; i++ {
		_, _ = h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	}
	h.clock.Advance(probeBackoffInitial)
}

func TestProbeReleasedOnCancelAndPrecheck(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a", ContextLimitTokens: 600}, config.WebTextCandidate{Model: "model-b", ContextLimitTokens: 600}))
	disableCandidate(t, h)

	// Local precheck failure on the probe releases it without penalty.
	long := `{"model":"gpt-6-web","input":"` + strings.Repeat("word ", 400) + `"}`
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, long); err == nil {
		t.Fatal("expected precheck failure")
	}
	// Pre-send cancel releases it too.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, responsesHello, false)
	if _, err := h.exec.Execute(ctx, h.auth, req, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-send cancel: %v", err)
	}
	callsBefore := h.web.calls()

	// Post-send cancel: hold the probe stream open, cancel, the probe is released.
	hold := make(chan struct{})
	defer close(hold)
	h.web.reply = func(_ int, model string) fakeReply {
		return fakeReply{body: sseBody(assistantMsg("m1", "probe", model)), hold: hold}
	}
	ctx, cancel = context.WithCancel(context.Background())
	req, opts = h.request(sdktranslator.FormatOpenAIResponse, responsesHello, true)
	result, err := h.exec.ExecuteStream(ctx, h.auth, req, opts)
	if err != nil {
		t.Fatalf("probe stream: %v", err)
	}
	if got := h.web.models(); got[len(got)-1] != "model-a" || h.web.calls() != callsBefore+1 {
		t.Fatalf("probe not sent to A: %v", got)
	}
	cancel()
	for range result.Chunks {
	}
	cand := Snapshot().Aliases[0].Candidates[0]
	if cand.Available || cand.NextProbeAt == nil || cand.NextProbeAt.After(h.clock.Now()) {
		t.Fatalf("post-send cancel did not release the probe: %+v", cand)
	}
	// Next request probes A again and restores it.
	h.web.reply = func(_ int, model string) fakeReply {
		return fakeReply{body: sseBody(assistantMsg("m1", "ok", model))}
	}
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if got := h.web.models(); got[len(got)-1] != "model-a" {
		t.Fatalf("probe not retried: %v", got)
	}
	if !Snapshot().Aliases[0].Candidates[0].Available {
		t.Fatal("candidate not restored")
	}
	if slotsHeld(h.auth.ID) != 0 {
		t.Fatalf("slots leaked: %d", slotsHeld(h.auth.ID))
	}
}

func slotsHeld(id string) int {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	return slots.counts[id]
}

func TestWildcardExpansionByGateNumber(t *testing.T) {
	wild := config.WebTextCandidate{Model: "chatgpt_alpha_model_external_access_reserved_gate_*"}
	h := newHarness(t, webTextConfig(wild, config.WebTextCandidate{Model: "gpt-6-t-mini"}))
	// Empty catalog: only the explicit candidate.
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if got := h.web.models(); got[0] != "gpt-6-t-mini" {
		t.Fatalf("empty catalog used %v", got)
	}
	snap := Snapshot()
	if len(snap.Aliases[0].Candidates) != 2 || snap.Aliases[0].Candidates[1].DisabledReason != reasonNotDiscovered {
		t.Fatalf("snapshot before discovery %+v", snap.Aliases[0])
	}
	h.web.modelsBody = `{"models":[{"slug":"chatgpt_alpha_model_external_access_reserved_gate_12"},{"slug":"chatgpt_alpha_model_external_access_reserved_gate_13"},{"slug":"gpt-6-t-mini"}]}`
	if err := RunDiscovery(context.Background(), CredentialsFor(h.cfg, h.auth), h.auth.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if got := h.web.models(); got[1] != "chatgpt_alpha_model_external_access_reserved_gate_13" {
		t.Fatalf("wildcard picked %v", got)
	}
	snap = Snapshot()
	cands := snap.Aliases[0].Candidates
	if len(cands) != 3 || cands[0].Model != "chatgpt_alpha_model_external_access_reserved_gate_13" || cands[0].ExpandedFrom != wild.Model ||
		cands[0].ContextLimitTokens != 100000 || cands[0].MaxChars != 0 || cands[2].Model != "gpt-6-t-mini" || cands[2].ContextLimitTokens != 22000 {
		t.Fatalf("expanded snapshot %+v", cands)
	}
	if len(snap.Catalog) != 3 || snap.LastSuccessAt == nil || snap.DiscoveryStale {
		t.Fatalf("catalog snapshot %+v", snap)
	}
	// Entries older than 24h leave the catalog.
	h.clock.Advance(25 * time.Hour)
	if snap = Snapshot(); len(snap.Catalog) != 0 || !snap.DiscoveryStale {
		t.Fatalf("catalog not expired: %+v", snap)
	}
}

func TestRunDiscoveryRejectsBadModels(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	for _, body := range []string{`{"models":[]}`, `{"items":[]}`, `not json`, `{"models":[{"slug":""}]}`} {
		h.web.modelsBody = body
		if err := RunDiscovery(context.Background(), CredentialsFor(h.cfg, h.auth), h.auth.ID); err == nil {
			t.Fatalf("body %s accepted", body)
		}
		snap := Snapshot()
		if snap.LastError == "" || snap.LastAttemptAt == nil || snap.LastSuccessAt != nil || len(snap.Catalog) != 0 {
			t.Fatalf("body %s snapshot %+v", body, snap)
		}
	}
}

func TestSnapshotFields(t *testing.T) {
	newHarness(t, webTextConfig(defaultCandidate()))
	SetInactiveReason("nonstream-keepalive-interval > 0")
	snap := Snapshot()
	if snap.Enabled || snap.DisabledReason != "nonstream-keepalive-interval > 0" {
		t.Fatalf("inactive snapshot %+v", snap)
	}
	SetInactiveReason("")
	raw, err := json.Marshal(Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	root := gjson.ParseBytes(raw)
	for _, key := range []string{"enabled", "disabled_reason", "last_attempt_at", "last_success_at", "discovery_stale", "last_error", "catalog", "aliases", "counters"} {
		if !root.Get(key).Exists() {
			t.Fatalf("missing %s in %s", key, raw)
		}
	}
	for _, key := range []string{"model", "expanded_from", "available", "disabled_reason", "consecutive_failures", "next_probe_at", "context_limit_tokens", "max_chars"} {
		if !root.Get("aliases.0.candidates.0." + key).Exists() {
			t.Fatalf("missing candidate %s in %s", key, raw)
		}
	}
	for _, key := range []string{"requests", "empty_response", "builtin_only", "context_length_exceeded", "unsupported_history", "tool_protocol_error", "candidate_unavailable", "malformed_tool_call", "extra_tool_call_dropped", "builtin_tool_calls", "model_mismatch", "model_unknown"} {
		if !root.Get("counters." + key).Exists() {
			t.Fatalf("missing counter %s", key)
		}
	}
	if !root.Get("enabled").Bool() || root.Get("aliases.0.alias").String() != testAlias {
		t.Fatalf("snapshot %s", raw)
	}
}

func TestEffectiveAliasesAndReset(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-b"}))
	if !IsEffectiveAlias("GPT-6-WEB(high)") || IsEffectiveAlias("gpt-6-web-max") || IsEffectiveAlias("team/gpt-6-web") {
		t.Fatal("alias matching wrong")
	}
	if got := EffectiveAliases(); len(got) != 1 || got[0] != testAlias {
		t.Fatalf("EffectiveAliases %v", got)
	}
	disableCandidate(t, h)
	// Same candidates: state kept.
	SetEffectiveAliases(h.cfg.WebText, []string{testAlias})
	if Snapshot().Aliases[0].Candidates[0].Available {
		t.Fatal("state reset although candidates unchanged")
	}
	// Changed candidate list: state reset.
	changed := webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-c"})
	SetEffectiveAliases(changed, []string{testAlias})
	if !Snapshot().Aliases[0].Candidates[0].Available {
		t.Fatal("state not reset after candidate change")
	}
	SetEffectiveAliases(changed, nil)
	if IsEffectiveAlias(testAlias) {
		t.Fatal("alias still effective")
	}
}

func TestConcurrencyLimitSurvivesReload(t *testing.T) {
	wt := webTextConfig(defaultCandidate())
	wt.MaxConcurrencyPerAccount = 1
	h := newHarness(t, wt)
	hold := make(chan struct{})
	h.web.reply = func(_ int, model string) fakeReply {
		return fakeReply{body: sseBody(assistantMsg("m1", "first", model)), hold: hold}
	}
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, responsesHello, true)
	result, err := h.exec.ExecuteStream(context.Background(), h.auth, req, opts)
	if err != nil {
		t.Fatalf("first stream: %v", err)
	}
	busy := func(exec *Executor) {
		t.Helper()
		_, errExec := exec.Execute(context.Background(), h.auth, req, opts)
		var capacity cliproxyexecutor.CapacityError
		if !errors.As(errExec, &capacity) || !capacity.AccountBusy() {
			t.Fatalf("expected AccountBusy, got %v", errExec)
		}
		_, errStream := exec.ExecuteStream(context.Background(), h.auth, req, opts)
		if !errors.As(errStream, &capacity) || !capacity.AccountBusy() {
			t.Fatalf("expected AccountBusy (stream), got %v", errStream)
		}
	}
	busy(h.exec)
	// Hot reload re-creates the executor; the held slot still counts.
	busy(New(h.cfg, h.img))
	other := *h.auth
	other.ID = "auth-2"
	close(hold)
	for range result.Chunks {
	}
	if slotsHeld(h.auth.ID) != 0 {
		t.Fatal("slot not released after the stream ended")
	}
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatalf("after release: %v", err)
	}
	if h.web.calls() != 2 {
		t.Fatalf("conversation calls = %d", h.web.calls())
	}
}

func TestLocalRejectionsSkipUpstream(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	cases := []struct {
		name   string
		ctx    context.Context
		source sdktranslator.Format
		body   string
		alt    string
		code   string
		status int
	}{
		{"websocket downstream", cliproxyexecutor.WithDownstreamWebsocket(context.Background()), sdktranslator.FormatOpenAIResponse, responsesHello, "", CodeUnsupportedTransport, 529},
		{"required upstream websocket", cliproxyexecutor.WithRequiredUpstreamWebsocket(context.Background()), sdktranslator.FormatOpenAIResponse, responsesHello, "", CodeUnsupportedHistory, 529},
		{"compact", context.Background(), sdktranslator.FormatOpenAIResponse, responsesHello, "responses/compact", CodeUnsupportedOperation, 400},
		{"previous_response_id", context.Background(), sdktranslator.FormatOpenAIResponse, `{"model":"gpt-6-web","previous_response_id":"resp_1","input":"hi"}`, "", CodeUnsupportedHistory, 529},
		{"image input", context.Background(), sdktranslator.FormatOpenAI, `{"model":"gpt-6-web","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]}`, "", CodeUnsupportedInput, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, opts := h.request(tc.source, tc.body, false)
			opts.Alt = tc.alt
			_, err := h.exec.Execute(tc.ctx, h.auth, req, opts)
			if code, status := gwCode(t, err); code != tc.code || status != tc.status {
				t.Fatalf("Execute %s/%d", code, status)
			}
			opts.Stream = true
			_, err = h.exec.ExecuteStream(tc.ctx, h.auth, req, opts)
			if code, status := gwCode(t, err); code != tc.code || status != tc.status {
				t.Fatalf("ExecuteStream %s/%d", code, status)
			}
		})
	}
	if h.web.calls() != 0 {
		t.Fatalf("upstream calls = %d", h.web.calls())
	}
}

func TestPostCommitModelNotFoundCountsCandidateFailure(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-b"}))
	h.web.reply = func(_ int, model string) fakeReply {
		if model == "model-a" {
			return fakeReply{body: assistantMsg("m1", "partial", model) + "\n\n" + jsonLine(map[string]any{"type": "error", "error": map[string]any{"code": "model_not_found", "message": "Model not found"}}) + "\n\n"}
		}
		return fakeReply{body: sseBody(assistantMsg("m1", "b", model))}
	}
	for i := 0; i < 3; i++ {
		text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responsesHello)
		var inStream *inStreamError
		if !errors.As(err, &inStream) || !strings.Contains(text, "partial") {
			t.Fatalf("attempt %d: expected in-stream error after partial text, got %v\n%s", i, err, text)
		}
	}
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if got := h.web.models(); got[len(got)-1] != "model-b" {
		t.Fatalf("models %v", got)
	}
}

func TestThinkingEffortForwarding(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "gpt-6-t-mini", ThinkingEffort: true}))
	run := func(model, payload string) any {
		t.Helper()
		req, opts := h.request(sdktranslator.FormatOpenAI, payload, false)
		req.Model = model
		if _, err := h.exec.Execute(context.Background(), h.auth, req, opts); err != nil {
			t.Fatalf("Execute %s: %v", model, err)
		}
		return h.web.lastBody()["thinking_effort"]
	}
	if got := run(testAlias, `{"model":"gpt-6-web","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`); got != "extended" {
		t.Fatalf("body effort high -> %v", got)
	}
	if got := run(testAlias+"(none)", `{"model":"gpt-6-web(none)","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`); got != "zero" {
		t.Fatalf("suffix none -> %v", got)
	}
	if got := run(testAlias, `{"model":"gpt-6-web","reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`); got != nil {
		t.Fatalf("medium -> %v", got)
	}
	SetEffectiveAliases(webTextConfig(config.WebTextCandidate{Model: "gpt-6-t-mini"}), []string{testAlias})
	if got := run(testAlias, `{"model":"gpt-6-web","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`); got != nil {
		t.Fatalf("candidate without thinking-effort -> %v", got)
	}
}

func TestReplacedContentNonStreamAndStream(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.reply = func(_ int, model string) fakeReply {
		return fakeReply{body: sseBody(assistantMsg("m1", "Stale A", model), jsonLine(map[string]any{"p": visiblePartPath, "o": "replace", "v": "Fresh B"}))}
	}
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(resp.Payload, "output.0.content.0.text").String(); got != "Fresh B" {
		t.Fatalf("non-stream text = %q", got)
	}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	var inStream *inStreamError
	if !errors.As(err, &inStream) {
		t.Fatalf("expected in-stream error, got %v\n%s", err, text)
	}
	if strings.Contains(text, "response.completed") || strings.Contains(text, "Fresh B") {
		t.Fatalf("stream must not complete with replaced text:\n%s", text)
	}
}

func TestMultiBacktickInlineExampleKeptNonStreamAndStream(t *testing.T) {
	call := `<tool_call>{"name":"get_weather","arguments":{"city":"Paris"}}</tool_call>`
	cases := map[string]string{
		"double with single inside": "Example: `` ` " + call + " `` done",
		"triple with double inside": "Example: ``` `` " + call + " ``` done",
		"single with double inside": "Example: ` `` " + call + " ` done",
		"line-start quad with pair": "```` `` " + call + " ```` done",
	}
	responses := `{"model":"gpt-6-web","input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			// One byte per chunk splits every backtick run across chunks.
			split := []string{assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:1])}
			for i := 1; i < len(text); i++ {
				split = append(split, contLine(text[i:i+1]))
			}
			bodies := map[string]string{
				"one chunk":      sseBody(assistantMsg("m1", text, "gpt-6-t-mini")),
				"byte per chunk": sseBody(split...),
			}
			for mode, body := range bodies {
				h := newHarness(t, webTextConfig(defaultCandidate()))
				h.web.reply = func(int, string) fakeReply { return fakeReply{body: body} }
				resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responses)
				if err != nil {
					t.Fatalf("%s non-stream: %v", mode, err)
				}
				out := gjson.ParseBytes(resp.Payload)
				if strings.Contains(string(resp.Payload), `"function_call"`) || out.Get("output.0.content.0.text").String() != text {
					t.Fatalf("%s non-stream output %s", mode, resp.Payload)
				}
				streamText, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responses)
				if err != nil {
					t.Fatalf("%s stream: %v", mode, err)
				}
				var got strings.Builder
				for _, p := range dataPayloads(streamText) {
					if p.Get("type").String() == "response.output_text.delta" {
						got.WriteString(p.Get("delta").String())
					}
				}
				if strings.Contains(streamText, `"function_call"`) || got.String() != text {
					t.Fatalf("%s stream text %q\n%s", mode, got.String(), streamText)
				}
			}
		})
	}
}

func TestMultiLineInlineExampleKeptNonStreamAndStream(t *testing.T) {
	call := `<tool_call>{"name":"get_weather","arguments":{"city":"Paris"}}</tool_call>`
	text := "Example: `\n" + call + "\n` done"
	nl := strings.IndexByte(text, '\n')
	responses := `{"model":"gpt-6-web","input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	bodies := map[string]string{
		"one chunk":             sseBody(assistantMsg("m1", text, "gpt-6-t-mini")),
		"chunk ends at newline": sseBody(assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:nl]), contLine(text[nl:])),
		"chunk starts after nl": sseBody(assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:nl+1]), contLine(text[nl+1:])),
	}
	for mode, body := range bodies {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.reply = func(int, string) fakeReply { return fakeReply{body: body} }
		resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responses)
		if err != nil {
			t.Fatalf("%s non-stream: %v", mode, err)
		}
		out := gjson.ParseBytes(resp.Payload)
		if strings.Contains(string(resp.Payload), `"function_call"`) || out.Get("output.0.content.0.text").String() != text {
			t.Fatalf("%s non-stream output %s", mode, resp.Payload)
		}
		streamText, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responses)
		if err != nil {
			t.Fatalf("%s stream: %v", mode, err)
		}
		var got strings.Builder
		for _, p := range dataPayloads(streamText) {
			if p.Get("type").String() == "response.output_text.delta" {
				got.WriteString(p.Get("delta").String())
			}
		}
		if strings.Contains(streamText, `"function_call"`) || got.String() != text {
			t.Fatalf("%s stream text %q\n%s", mode, got.String(), streamText)
		}
	}
}

func TestClosingFenceWithTrailingTextKeptNonStreamAndStream(t *testing.T) {
	call := `<tool_call>{"name":"get_weather","arguments":{"city":"Paris"}}</tool_call>`
	text := "Example:\n~~~text\n~~~yaml\n" + call + "\n~~~\ndone"
	cut := strings.Index(text, "~~~yaml") + 3
	responses := `{"model":"gpt-6-web","input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	bodies := map[string]string{
		"one chunk":              sseBody(assistantMsg("m1", text, "gpt-6-t-mini")),
		"trailing text in chunk": sseBody(assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:cut]), contLine(text[cut:])),
	}
	for mode, body := range bodies {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.reply = func(int, string) fakeReply { return fakeReply{body: body} }
		resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responses)
		if err != nil {
			t.Fatalf("%s non-stream: %v", mode, err)
		}
		out := gjson.ParseBytes(resp.Payload)
		if strings.Contains(string(resp.Payload), `"function_call"`) || out.Get("output.0.content.0.text").String() != text {
			t.Fatalf("%s non-stream output %s", mode, resp.Payload)
		}
		streamText, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responses)
		if err != nil {
			t.Fatalf("%s stream: %v", mode, err)
		}
		var got strings.Builder
		for _, p := range dataPayloads(streamText) {
			if p.Get("type").String() == "response.output_text.delta" {
				got.WriteString(p.Get("delta").String())
			}
		}
		if strings.Contains(streamText, `"function_call"`) || got.String() != text {
			t.Fatalf("%s stream text %q\n%s", mode, got.String(), streamText)
		}
	}
}

func TestFunctionArgumentsNotObjectKeptAsTextNonStreamAndStream(t *testing.T) {
	responses := `{"model":"gpt-6-web","input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]}`
	for _, call := range []string{
		`<tool_call>{"name":"get_weather"}</tool_call>`,
		`<tool_call>{"name":"get_weather","arguments":null}</tool_call>`,
		`<tool_call>{"name":"get_weather","arguments":"{} trailing"}</tool_call>`,
	} {
		text := "Answer: " + call
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.reply = func(int, string) fakeReply { return fakeReply{body: sseBody(assistantMsg("m1", text, "gpt-6-t-mini"))} }
		resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responses)
		if err != nil {
			t.Fatalf("%s non-stream: %v", call, err)
		}
		if strings.Contains(string(resp.Payload), `"function_call"`) || gjson.GetBytes(resp.Payload, "output.0.content.0.text").String() != text {
			t.Fatalf("%s non-stream output %s", call, resp.Payload)
		}
		streamText, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responses)
		if err != nil {
			t.Fatalf("%s stream: %v", call, err)
		}
		var got strings.Builder
		for _, p := range dataPayloads(streamText) {
			if p.Get("type").String() == "response.output_text.delta" {
				got.WriteString(p.Get("delta").String())
			}
		}
		if strings.Contains(streamText, `"function_call"`) || got.String() != text {
			t.Fatalf("%s stream text %q", call, got.String())
		}
	}
}
