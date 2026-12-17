package webtext

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// parallelHarness is a codex-shape harness whose alias sets
// parallel-tool-calls and the given tool protocol.
func parallelHarness(t *testing.T, protocol string, parallel bool) *harness {
	t.Helper()
	wt := webTextConfig(defaultCandidate())
	wt.Models[0].ToolProtocol = protocol
	// Unset is the default (on); explicit false is the old one-call mode.
	wt.Models[0].ParallelToolCalls = nil
	if !parallel {
		wt.Models[0].ParallelToolCalls = &parallel
	}
	wt.Models[0].CodexShape = &config.WebTextCodexShape{Enabled: true, PrefixTokens: shapePrefix, PrefixCachedTokens: shapeCached, AccessPrograms: `{"cyber":"standard"}`}
	wt.Normalize()
	return newHarness(t, wt)
}

const parallelTools = `"tools":[{"type":"function","name":"get_time","parameters":{"type":"object","properties":{}}},{"type":"function","name":"add","parameters":{"type":"object","properties":{"expr":{"type":"string"}},"required":["expr"]}}]`

func parallelPayload(clientParallel string) string {
	p := `{"model":"` + testAlias + `","input":[{"type":"message","role":"user","content":"get the time and compute 1+2"}],` + parallelTools
	if clientParallel != "" {
		p += `,"parallel_tool_calls":` + clientParallel
	}
	return p + `}`
}

const twoActions = "I will do both.\nACTION: get_time\n```json\n{}\n```\nACTION: add\n```json\n{\"expr\":\"1+2\"}\n```"

func systemText(p *prepared) string {
	for _, m := range p.web.Messages {
		if m.Role == RoleSystem {
			return m.Text
		}
	}
	return ""
}

// With parallel-tool-calls, an ACTION reply with two actions becomes two
// calls, and the shaped response echoes the client's parallel_tool_calls.
func TestParallelActionsTwoCalls(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h := parallelHarness(t, toolProtocolAction, true)
		payload := parallelPayload("")
		p := preparedShape(t, h, sdktranslator.FormatOpenAIResponse, payload)
		if !p.web.ParallelActions || !p.web.Tools.Parallel {
			t.Fatalf("parallel actions %v tools %v", p.web.ParallelActions, p.web.Tools.Parallel)
		}
		sys := systemText(p)
		if !strings.Contains(sys, actionParallelRule) || strings.Contains(sys, "Exactly one ACTION per reply") || !strings.Contains(sys, actionParallelAction) {
			t.Fatalf("system text:\n%s", sys)
		}
		resp := shapeResponse(t, h, stream, payload, assistantMsg("m1", twoActions, "gpt-6-t-mini"))
		if got := outputTypes(resp); got != "function_call,function_call" {
			t.Fatalf("stream=%v output %s", stream, got)
		}
		out := resp.Get("output").Array()
		if out[0].Get("name").String() != "get_time" || out[1].Get("name").String() != "add" || out[1].Get("arguments").String() != `{"expr":"1+2"}` {
			t.Fatalf("calls %s", resp.Get("output").Raw)
		}
		if out[0].Get("call_id").String() == out[1].Get("call_id").String() {
			t.Fatalf("same call ids %s", resp.Get("output").Raw)
		}
		if resp.Get("parallel_tool_calls").Raw != "true" {
			t.Fatalf("parallel_tool_calls %s", resp.Get("parallel_tool_calls").Raw)
		}
	}
}

// A client that turned parallel calls off keeps one ACTION per reply.
func TestParallelActionsClientFalse(t *testing.T) {
	h := parallelHarness(t, toolProtocolAction, true)
	payload := parallelPayload("false")
	p := preparedShape(t, h, sdktranslator.FormatOpenAIResponse, payload)
	if p.web.ParallelActions || !strings.Contains(systemText(p), "Exactly one ACTION per reply") {
		t.Fatalf("parallel actions %v system:\n%s", p.web.ParallelActions, systemText(p))
	}
	resp := shapeResponse(t, h, false, payload, assistantMsg("m1", twoActions, "gpt-6-t-mini"))
	if got := outputTypes(resp); got != "function_call" || resp.Get("parallel_tool_calls").Raw != "false" {
		t.Fatalf("output %s parallel %s", got, resp.Get("parallel_tool_calls").Raw)
	}
}

// Without the alias setting the behaviour is unchanged: one ACTION per reply
// and a shaped response declaring parallel_tool_calls false.
func TestParallelActionsOffByDefault(t *testing.T) {
	h := parallelHarness(t, toolProtocolAction, false)
	payload := parallelPayload("true")
	p := preparedShape(t, h, sdktranslator.FormatOpenAIResponse, payload)
	if p.web.ParallelActions || p.web.Tools.Parallel || systemText(p) != identityHead+"\n\n"+actionSystemText(p.web.Terminal, false) {
		t.Fatalf("parallel actions %v tools %v system:\n%s", p.web.ParallelActions, p.web.Tools.Parallel, systemText(p))
	}
	resp := shapeResponse(t, h, false, payload, assistantMsg("m1", twoActions, "gpt-6-t-mini"))
	if got := outputTypes(resp); got != "function_call" || resp.Get("parallel_tool_calls").Raw != "false" {
		t.Fatalf("output %s parallel %s", got, resp.Get("parallel_tool_calls").Raw)
	}
}

// The <tool_call> protocol under codex-shape follows the client's parallel
// value when the alias allows parallel tool calls.
func TestParallelToolCallShapeAllowed(t *testing.T) {
	h := parallelHarness(t, toolProtocolToolCall, true)
	payload := parallelPayload("true")
	if p := preparedShape(t, h, sdktranslator.FormatOpenAIResponse, payload); !p.web.Tools.Parallel || p.web.ParallelActions {
		t.Fatalf("tools parallel %v actions %v", p.web.Tools.Parallel, p.web.ParallelActions)
	}
	two := `<tool_call>{"name":"get_time","arguments":{}}</tool_call>` + "\n" + `<tool_call>{"name":"add","arguments":{"expr":"1+2"}}</tool_call>`
	resp := shapeResponse(t, h, false, payload, assistantMsg("m1", two, "gpt-6-t-mini"))
	if got := outputTypes(resp); got != "function_call,function_call" || resp.Get("parallel_tool_calls").Raw != "true" {
		t.Fatalf("output %s parallel %s", got, resp.Get("parallel_tool_calls").Raw)
	}
}

// decideAction with parallel keeps every valid action in order; a malformed
// action or a terminal header after a valid one is ignored.
func TestDecideActionParallel(t *testing.T) {
	tools := actionReq(t, "").Tools
	text := "ACTION: exec_command\n```json\n{\"cmd\":\"ls\"}\n```\nACTION: exec_command\n```json\nnot json\n```\nACTION: exec_command\n```json\n{\"cmd\":\"pwd\"}\n```\nACTION: done\nall done"
	d := decideAction(oneText(text), tools, "done", 0, callIDs(), true)
	if d.call == nil || len(d.more) != 1 || d.unresolved || d.malformed != 1 || d.extra != 0 {
		t.Fatalf("decision %+v", d)
	}
	if !strings.Contains(d.call.Arguments, `"ls"`) || !strings.Contains(d.more[0].Arguments, `"pwd"`) {
		t.Fatalf("calls %s / %s", d.call.Arguments, d.more[0].Arguments)
	}
	single := decideAction(oneText(text), tools, "done", 0, callIDs(), false)
	if single.call == nil || len(single.more) != 0 || single.extra != 2 {
		t.Fatalf("single decision %+v", single)
	}
}

// The retry reminder of a parallel ACTION request does not ask for exactly
// one block.
func TestParallelActionsRetryReminder(t *testing.T) {
	h := parallelHarness(t, toolProtocolAction, true)
	p := preparedShape(t, h, sdktranslator.FormatOpenAIResponse, parallelPayload(""))
	retry := p.web.RetryRequest()
	if retry == nil || !retry.ParallelActions {
		t.Fatalf("retry %+v", retry)
	}
	last := retry.Messages[len(retry.Messages)-1].Text
	if !strings.Contains(last, actionParallelRetry) || strings.Contains(last, actionRetryReminder) {
		t.Fatalf("retry text:\n%s", last)
	}
}

// parallel-tool-calls is on unless explicitly false, and Normalize keeps the
// explicit value.
func TestParallelToolCallsDefaultOn(t *testing.T) {
	off, on := false, true
	for _, c := range []struct {
		value *bool
		want  bool
	}{{nil, true}, {&on, true}, {&off, false}} {
		wt := config.WebTextConfig{Enabled: true, Models: []config.WebTextModel{{Alias: testAlias, Candidates: []config.WebTextCandidate{defaultCandidate()}, ParallelToolCalls: c.value}}}
		wt.Normalize()
		if got := wt.Models[0].ParallelToolCallsEnabled(); got != c.want {
			t.Fatalf("value %v: enabled %v", c.value, got)
		}
		newHarness(t, wt)
		if got := aliasParallelToolCalls(testAlias); got != c.want {
			t.Fatalf("value %v: alias %v", c.value, got)
		}
	}
}
