package helps

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func parallelState(body []byte) string {
	value := gjson.GetBytes(body, "parallel_tool_calls")
	if !value.Exists() {
		return "absent"
	}
	return value.Raw
}

func TestRestoreCodexClientParallelToolCalls(t *testing.T) {
	translatedTrue := []byte(`{"model":"m","parallel_tool_calls":true,"tools":[{"type":"function","name":"f"}]}`)
	cases := []struct {
		name   string
		from   string
		client string
		want   string
	}{
		{"responses false", "openai-response", `{"parallel_tool_calls":false}`, "false"},
		{"responses true", "openai-response", `{"parallel_tool_calls":true}`, "true"},
		{"responses absent", "openai-response", `{"model":"m"}`, "absent"},
		{"responses non-boolean keeps translator", "openai-response", `{"parallel_tool_calls":"no"}`, "true"},
		{"responses null keeps translator", "openai-response", `{"parallel_tool_calls":null}`, "true"},
		{"chat false", "openai", `{"parallel_tool_calls":false}`, "false"},
		{"chat true", "openai", `{"parallel_tool_calls":true}`, "true"},
		{"chat absent", "openai", `{"messages":[]}`, "absent"},
		{"chat null", "openai", `{"parallel_tool_calls":null}`, "absent"},
		{"claude untouched", "claude", `{"parallel_tool_calls":false}`, "true"},
		{"invalid client json untouched", "openai-response", `{`, "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := RestoreCodexClientParallelToolCalls(tc.from, []byte(tc.client), translatedTrue)
			if got := parallelState(out); got != tc.want {
				t.Fatalf("parallel_tool_calls = %s, want %s (out=%s)", got, tc.want, out)
			}
		})
	}
	if out := RestoreCodexClientParallelToolCalls("openai-response", []byte(`{"parallel_tool_calls":false}`), nil); out != nil {
		t.Fatalf("empty translation should stay empty, got %s", out)
	}
}

func TestNormalizeCodexParallelToolCalls(t *testing.T) {
	liteHeaders := http.Header{}
	liteHeaders.Set("X-Openai-Internal-Codex-Responses-Lite", "true")
	cases := []struct {
		name    string
		body    string
		headers http.Header
		apiKey  bool
		want    string
	}{
		{"oauth no tools false kept", `{"parallel_tool_calls":false}`, nil, false, "false"},
		{"oauth empty tools false kept", `{"tools":[],"parallel_tool_calls":false}`, nil, false, "false"},
		{"oauth tools false kept", `{"tools":[{"type":"function","name":"f"}],"parallel_tool_calls":false}`, nil, false, "false"},
		{"oauth absent not added", `{"tools":[{"type":"function","name":"f"}]}`, nil, false, "absent"},
		{"api key no tools dropped", `{"parallel_tool_calls":false}`, nil, true, "absent"},
		{"api key empty tools dropped", `{"tools":[],"parallel_tool_calls":true}`, nil, true, "absent"},
		{"api key tools kept", `{"tools":[{"type":"function","name":"f"}],"parallel_tool_calls":false}`, nil, true, "false"},
		{"api key additional tools kept", `{"input":[{"type":"additional_tools","tools":[{"type":"custom","name":"exec"}]}],"parallel_tool_calls":false}`, nil, true, "false"},
		{"api key empty additional tools dropped", `{"input":[{"type":"additional_tools","tools":[]}],"parallel_tool_calls":false}`, nil, true, "absent"},
		{"api key absent stays absent", `{"input":"hi"}`, nil, true, "absent"},
		{"lite header forces false", `{"tools":[{"type":"function","name":"f"}],"parallel_tool_calls":true}`, liteHeaders, false, "false"},
		{"lite metadata forces false for api key", `{"parallel_tool_calls":true,"client_metadata":{"ws_request_header_x_openai_internal_codex_responses_lite":"true"}}`, nil, true, "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := NormalizeCodexParallelToolCalls([]byte(tc.body), tc.headers, tc.apiKey)
			if got := parallelState(out); got != tc.want {
				t.Fatalf("parallel_tool_calls = %s, want %s (out=%s)", got, tc.want, out)
			}
		})
	}
}

func TestCodexRequestBodyHasTools(t *testing.T) {
	cases := map[string]bool{
		`{"tools":[{"type":"function"}]}`: true,
		`{"tools":[]}`:                    false,
		`{}`:                              false,
		`{"input":[{"type":"message"},{"type":"additional_tools","tools":[{}]}]}`: true,
		`{"input":[{"type":"additional_tools","tools":[]}]}`:                      false,
		`{"input":[{"type":"additional_tools"}]}`:                                 false,
		`{"input":"hi"}`:                false,
		`{"tools":{"type":"function"}}`: false,
	}
	for body, want := range cases {
		if got := CodexRequestBodyHasTools([]byte(body)); got != want {
			t.Errorf("CodexRequestBodyHasTools(%s) = %v, want %v", body, got, want)
		}
	}
}

func headerValues(h http.Header, name string) []string {
	var out []string
	for key, values := range h {
		if strings.EqualFold(key, name) {
			out = append(out, values...)
		}
	}
	return out
}

func TestApplyCodexUpstreamAlignHeaders(t *testing.T) {
	body := []byte(`{"model":"gpt-5.6-luna","input":[{"type":"message","role":"user","content":"hi"}]}`)
	compactBody := []byte(`{"model":"gpt-5.6-luna","input":[{"type":"message"},{"type":"compaction_trigger"}]}`)
	cases := []struct {
		name     string
		apiKey   bool
		body     []byte
		in       http.Header
		wantBeta []string
		wantHint []string
	}{
		{name: "oauth defaults", body: body, in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=gpt-5.6-luna"}},
		{name: "oauth keeps client beta", body: body, in: http.Header{"X-Codex-Beta-Features": {"foo"}}, wantBeta: []string{"foo"}, wantHint: []string{"model=gpt-5.6-luna"}},
		{name: "oauth keeps lowercase beta", body: body, in: http.Header{"x-codex-beta-features": {"foo,bar"}}, wantBeta: []string{"foo,bar"}, wantHint: []string{"model=gpt-5.6-luna"}},
		{name: "oauth blank beta replaced", body: body, in: http.Header{"X-Codex-Beta-Features": {"  "}}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=gpt-5.6-luna"}},
		{name: "oauth compaction appends", body: compactBody, in: http.Header{"x-codex-beta-features": {"foo"}}, wantBeta: []string{"foo,remote_compaction_v2"}, wantHint: []string{"model=gpt-5.6-luna"}},
		{name: "oauth compaction dedupes", body: compactBody, in: http.Header{"X-Codex-Beta-Features": {"remote_compaction_v2, foo"}}, wantBeta: []string{"remote_compaction_v2, foo"}, wantHint: []string{"model=gpt-5.6-luna"}},
		{name: "api key no beta", apiKey: true, body: body, in: http.Header{}, wantBeta: nil, wantHint: nil},
		{name: "api key keeps client beta", apiKey: true, body: body, in: http.Header{"X-Codex-Beta-Features": {"foo"}}, wantBeta: []string{"foo"}, wantHint: nil},
		{name: "api key compaction appends", apiKey: true, body: compactBody, in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: nil},
		{name: "api key strips client hint", apiKey: true, body: body, in: http.Header{"X-Codex-Routing-Hint": {"model=evil"}}, wantBeta: nil, wantHint: nil},
		{name: "oauth replaces every hint spelling", body: body, in: http.Header{"x-codex-routing-hint": {"model=evil"}, "X-Codex-Routing-Hint": {"model=x", "model=y"}}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=gpt-5.6-luna"}},
		{name: "priority tier", body: []byte(`{"model":"m1","service_tier":"priority"}`), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=m1;tier=priority"}},
		{name: "fast tier", body: []byte(`{"model":"m1","service_tier":" Fast "}`), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=m1;tier=priority"}},
		{name: "flex tier", body: []byte(`{"model":"m1","service_tier":"flex"}`), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=m1;tier=flex"}},
		{name: "ultrafast tier", body: []byte(`{"model":"m1","service_tier":"ultrafast"}`), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=m1;tier=ultrafast"}},
		{name: "auto tier dropped", body: []byte(`{"model":"m1","service_tier":"auto"}`), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=m1"}},
		{name: "default tier dropped", body: []byte(`{"model":"m1","service_tier":"default"}`), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: []string{"model=m1"}},
		{name: "model with semicolon", body: []byte(`{"model":"a;b"}`), in: http.Header{"X-Codex-Routing-Hint": {"model=evil"}}, wantBeta: []string{"remote_compaction_v2"}, wantHint: nil},
		{name: "model with equals", body: []byte(`{"model":"a=b"}`), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: nil},
		{name: "blank model", body: []byte(`{"model":"  "}`), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: nil},
		{name: "invalid header value", body: []byte("{\"model\":\"a\\nb\"}"), in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: nil},
		{name: "nil body", body: nil, in: http.Header{}, wantBeta: []string{"remote_compaction_v2"}, wantHint: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ApplyCodexUpstreamAlignHeaders(tc.in, tc.apiKey, tc.body)
			if got := headerValues(tc.in, "X-Codex-Beta-Features"); strings.Join(got, "|") != strings.Join(tc.wantBeta, "|") {
				t.Fatalf("beta = %q, want %q", got, tc.wantBeta)
			}
			if got := headerValues(tc.in, "X-Codex-Routing-Hint"); strings.Join(got, "|") != strings.Join(tc.wantHint, "|") {
				t.Fatalf("hint = %q, want %q", got, tc.wantHint)
			}
		})
	}
	ApplyCodexUpstreamAlignHeaders(nil, false, body)
}
