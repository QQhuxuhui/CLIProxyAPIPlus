package webtext

import (
	"strings"
	"testing"
)

// Frames of the final answer of a live ChatGPT web capture (weather question,
// 2026-12-08), shortened: the answer streams as batches of patch operations
// that update parts/0 together with UI metadata (model_dil_v2). One batch
// carries a "remove" operation without "v"; that batch used to be dropped as a
// whole, losing the parts/0 append it carried (the client saw
// `<text color="secondary：**` with the middle of the answer missing).
var liveWeatherFrames = []string{
	`data: {"v":{"message":{"id":"200873e5-1150-42a6-80bf-8fa982fcd445","author":{"role":"assistant","name":null,"metadata":{"real_author":"tool:web"}},"content":{"content_type":"text","parts":["北京"]},"status":"in_progress","end_turn":null,"weight":1.0,"metadata":{"model_dil_v2":{"code":"DIL.render()","constants":{"0":"北京"},"fallbackMarkdown":"北京","fallbackMarkdownVersion":1},"model_slug":"gpt-6-t-mini"},"recipient":"all","channel":"final"},"conversation_id":"c1","error":null},"c":20}`,
	`data: {"o":"patch","v":[{"p":"/message/content/parts/0","o":"append","v":"现在比较冷。\n\n<box border radius=\"2xl\" padding={3} gap={3}>\n  <grid columns={2} gap={3}>\n    <grid-item>\n      <text color=\"secondary"},{"p":"/message/metadata/model_dil_v2/code","o":"replace","v":"DIL.render()"},{"p":"/message/metadata/model_dil_v2/fallbackMarkdown","o":"append","v":"现在比较冷。"},{"p":"/message/metadata/model_dil_v2/recoveryDiagnostics","o":"add","v":[{"code":"unterminated_tag","action":"recovered_parse","line":5,"column":7}]}]}`,
	`data: {"v":[{"p":"/message/content/parts/0","o":"append","v":"\" size=\"xs\">夜间降水概率</text>\n      **1%**\n    </grid-item>\n  </grid>\n</box>\n\n**出行建议"},{"p":"/message/metadata/model_dil_v2/code","o":"replace","v":"DIL.render()"},{"p":"/message/metadata/model_dil_v2/constants","o":"append","v":{"24":"-2°C"}},{"p":"/message/metadata/model_dil_v2/fallbackMarkdown","o":"append","v":"\n\n夜间降水概率\n\n**1%**"},{"p":"/message/metadata/model_dil_v2/recoveryDiagnostics","o":"remove"}]}`,
	`data: {"v":[{"p":"/message/content/parts/0","o":"append","v":"：**\n- 🧥 建议穿羽绒服。"},{"p":"/message/metadata/model_dil_v2/fallbackMarkdown","o":"replace","v":"北京现在比较冷。"}]}`,
	`data: {"v":[{"p":"/message/status","o":"replace","v":"finished_successfully"},{"p":"/message/end_turn","o":"replace","v":true},{"p":"/message/metadata","o":"append","v":{"finish_details":{"type":"stop","stop_tokens":[200002]}}}]}`,
	`data: {"type":"message_stream_complete","conversation_id":"c1"}`,
	`data: [DONE]`,
}

const liveWeatherRaw = "北京现在比较冷。\n\n<box border radius=\"2xl\" padding={3} gap={3}>\n  <grid columns={2} gap={3}>\n    <grid-item>\n      <text color=\"secondary\" size=\"xs\">夜间降水概率</text>\n      **1%**\n    </grid-item>\n  </grid>\n</box>\n\n**出行建议：**\n- 🧥 建议穿羽绒服。"

func TestDecoderPatchBatchWithRemoveOperationKeepsText(t *testing.T) {
	if got := visibleText(decodeAll(liveWeatherFrames...)); got != liveWeatherRaw {
		t.Fatalf("visible text\n got %q\nwant %q", got, liveWeatherRaw)
	}
	// A batch made only of removals is a batch too (no text, no error).
	events := decodeAll(assistantMsg("m1", "a", ""), `data: {"v":[{"p":"/message/metadata/x","o":"remove"}]}`, appendLine("b"))
	if got := visibleText(events); got != "ab" {
		t.Fatalf("visible text %q", got)
	}
}

func TestPipelineLiveWeatherCardCleaned(t *testing.T) {
	want := "北京现在比较冷。\n\n夜间降水概率\n**1%**\n\n**出行建议：**\n- 🧥 建议穿羽绒服。"
	for _, buffered := range []bool{false, true} {
		req := reqFor(t, `{"input":"hi"}`)
		dec := NewDecoder()
		proc := NewProcessor(ProcessorOptions{Request: req, Buffered: buffered})
		var b strings.Builder
		for _, l := range liveWeatherFrames {
			for _, ev := range dec.FeedLine(l) {
				ops, _ := proc.Handle(ev)
				for _, op := range ops {
					b.WriteString(op.Text)
				}
			}
		}
		ops, _, err := proc.Finish(nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range ops {
			b.WriteString(op.Text)
		}
		if b.String() != want {
			t.Fatalf("buffered=%v\n got %q\nwant %q", buffered, b.String(), want)
		}
	}
}

// Frames of a live capture (2026-12-08, lookup_order with the old tool
// prompt): the model called the built-in functions.exec in the middle of its
// answer. Upstream then streams the answer as fragment messages (c=17, c=24,
// metadata.is_message_fragment) plus one merged answer message (c=18,
// metadata.is_merged_message) and alternates frames between them by "c".
// Ignoring "c" applied both copies of every piece to one message and the
// client saw each piece twice ("我\n\n我\n\n...请稍后重试。请稍后重试。").
// Metadata is trimmed; text, indices and order are as captured.
var liveFragmentFrames = []string{
	`data: {"c":9,"v":{"message":{"id":"e1470efb-86f2-4b6e-9bca-712bccfa3b08","author":{"role":"assistant"},"recipient":"functions.exec","channel":"commentary","content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":10,"v":{"message":{"id":"369d26fd-0232-4b3a-ae78-1762d6bc7005","author":{"role":"tool"},"recipient":"all","channel":null,"content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":11,"v":{"message":{"id":"d65335ea-2eb7-4805-8987-5d3186fb8172","author":{"role":"assistant"},"recipient":"functions.exec","channel":"commentary","content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":12,"v":{"message":{"id":"25e26d13-97ac-4ba8-b8d5-46376032b823","author":{"role":"tool"},"recipient":"all","channel":null,"content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":13,"v":{"message":{"id":"7da8aa35-b04a-49c6-bbda-8d2794d0de17","author":{"role":"assistant"},"recipient":"functions.exec","channel":"commentary","content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":14,"v":{"message":{"id":"d15e3b7d-87fe-466c-bfdc-4bab58754ea1","author":{"role":"tool"},"recipient":"all","channel":null,"content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":15,"v":{"message":{"id":"86a21378-3335-46ff-bd21-f71846c158e9","author":{"role":"assistant"},"recipient":"functions.exec","channel":"commentary","content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":16,"v":{"message":{"id":"916005e0-95e2-4aeb-aa39-e19adee2a71a","author":{"role":"tool"},"recipient":"all","channel":null,"content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":17,"v":{"message":{"id":"e06c28e2-0623-4dd3-a384-7fe59d76bee3","author":{"role":"assistant"},"recipient":"all","channel":"final","content":{"content_type":"text","parts":["我"]},"status":"in_progress","metadata":{"is_message_fragment":true,"merged_message_id":"e3a378e0-a908-4066-a38b-3f9a1d7a9fc2","model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":18,"v":{"message":{"id":"e3a378e0-a908-4066-a38b-3f9a1d7a9fc2","author":{"role":"assistant"},"recipient":"all","channel":"final","content":{"content_type":"text","parts":["我"]},"status":"in_progress","metadata":{"is_merged_message":true,"model_slug":"gpt-6-t-mini","source_message_ids":["e06c28e2-0623-4dd3-a384-7fe59d76bee3"]}}}}`,
	`data: {"p":"/message/content/parts/0","o":"append","v":"来帮你查询订单 **A123** 的最新状态。\n\n","c":17}`,
	`data: {"p":"","o":"patch","v":[{"p":"/message/update_time","o":"replace","v":1796724910.4960465},{"p":"/message/content/parts/0","o":"append","v":"来帮你查询订单 **A123** 的最新状态。\n\n"}],"c":18}`,
	`data: {"v":[{"p":"/message/status","o":"replace","v":"finished_successfully"},{"p":"/message/end_turn","o":"replace","v":false}],"c":17}`,
	`data: {"p":"/message/update_time","o":"replace","v":1796724910.500346,"c":18}`,
	`data: {"p":"","o":"add","c":19,"v":{"message":{"id":"d638ec3c-c9a8-45e4-98fe-2b830565b0e3","author":{"role":"assistant"},"recipient":"functions.exec","channel":"commentary","content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":20,"v":{"message":{"id":"1f144c57-6ed6-4f31-9f3b-f060f5bd05d5","author":{"role":"tool"},"recipient":"all","channel":null,"content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":21,"v":{"message":{"id":"64133be0-cbf0-4270-813a-957df24254fc","author":{"role":"assistant"},"recipient":"functions.exec","channel":"commentary","content":{"content_type":"text","parts":[""]},"status":"in_progress","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"o":"patch","v":[{"p":"/message/status","o":"replace","v":"finished_successfully"},{"p":"/message/end_turn","o":"replace","v":false}]}`,
	`data: {"o":"add","c":22,"v":{"message":{"id":"c0e79632-2077-4734-9f8a-d7fb7c610387","author":{"role":"tool"},"recipient":"all","channel":null,"content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":23,"v":{"message":{"id":"3e86369f-e7f7-40ea-b49f-70e35e04d303","author":{"role":"assistant"},"recipient":"all","channel":null,"content":{"content_type":"reasoning_recap"},"status":"finished_successfully","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"c":24,"v":{"message":{"id":"c3b6d6ca-9f19-450c-bbd6-636d328b8d40","author":{"role":"assistant"},"recipient":"all","channel":"final","content":{"content_type":"text","parts":["目前"]},"status":"in_progress","metadata":{"is_message_fragment":true,"merged_message_id":"e3a378e0-a908-4066-a38b-3f9a1d7a9fc2","model_slug":"gpt-6-t-mini"}}}}`,
	`data: {"v":[{"p":"/message/update_time","o":"replace","v":1796724910.7386982},{"p":"/message/content/parts/0","o":"append","v":"目前"},{"p":"/message/end_turn","o":"replace","v":null}],"c":18}`,
	`data: {"p":"/message/content/parts/0","o":"append","v":"还没有获取到","c":24}`,
	`data: {"p":"","o":"patch","v":[{"p":"/message/update_time","o":"replace","v":1796724910.7878387},{"p":"/message/content/parts/0","o":"append","v":"还没有获取到"}],"c":18}`,
	`data: {"p":"/message/content/parts/0","o":"append","v":"订单系统的查询结果。请稍后重试。","c":24}`,
	`data: {"p":"","o":"patch","v":[{"p":"/message/update_time","o":"replace","v":1796724910.8553302},{"p":"/message/content/parts/0","o":"append","v":"订单系统的查询结果。请稍后重试。"}],"c":18}`,
	`data: {"v":[{"p":"/message/status","o":"replace","v":"finished_successfully"},{"p":"/message/end_turn","o":"replace","v":true}],"c":24}`,
	`data: {"p":"/message/update_time","o":"replace","v":1796724910.859553,"c":18}`,
	`data: {"p":"","o":"patch","v":[{"p":"/message/update_time","o":"replace","v":1796724910.8712916},{"p":"/message/status","o":"replace","v":"finished_successfully"},{"p":"/message/end_turn","o":"replace","v":true}]}`,
	`data: {"type":"message_stream_complete"}`,
	`data: [DONE]`,
}

const liveFragmentAnswer = "我来帮你查询订单 **A123** 的最新状态。\n\n目前还没有获取到订单系统的查询结果。请稍后重试。"

func TestDecoderMessageIndexAndFragments(t *testing.T) {
	events := decodeAll(liveFragmentFrames...)
	if got := visibleText(events); got != liveFragmentAnswer {
		t.Fatalf("visible text\n got %q\nwant %q", got, liveFragmentAnswer)
	}
	builtin, newMsgs := 0, 0
	for _, ev := range events {
		switch ev.Kind {
		case EventBuiltinToolCall:
			builtin++
		case EventNewAssistantMessage:
			newMsgs++
		case EventReplaceText, EventStreamError:
			t.Fatalf("unexpected event %+v", ev)
		}
	}
	if builtin != 6 || newMsgs != 1 {
		t.Fatalf("builtin=%d new messages=%d", builtin, newMsgs)
	}
}

func TestPipelineLiveFragmentsNotDuplicated(t *testing.T) {
	for _, buffered := range []bool{false, true} {
		req := reqFor(t, `{"input":"hi"}`)
		dec := NewDecoder()
		proc := NewProcessor(ProcessorOptions{Request: req, Buffered: buffered})
		var b strings.Builder
		for _, l := range liveFragmentFrames {
			ops, _ := feed(dec, proc, l)
			for _, op := range ops {
				b.WriteString(op.Text)
			}
		}
		ops, outcome, err := proc.Finish(nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range ops {
			b.WriteString(op.Text)
		}
		if b.String() != liveFragmentAnswer || outcome.Counters.BuiltinToolCalls != 6 {
			t.Fatalf("buffered=%v builtin=%d\n got %q\nwant %q", buffered, outcome.Counters.BuiltinToolCalls, b.String(), liveFragmentAnswer)
		}
	}
}

// A frame without "c" keeps addressing the message of the last "c"; an
// unknown index keeps the current message.
func TestDecoderMessageIndexCursor(t *testing.T) {
	add := func(c int, id string, fragment bool) string {
		md := map[string]any{"model_slug": "gpt-6"}
		if fragment {
			md["is_message_fragment"] = true
		}
		return jsonLine(map[string]any{"c": c, "v": map[string]any{"message": map[string]any{
			"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "all",
			"content": map[string]any{"content_type": "text", "parts": []any{""}}, "status": "in_progress", "metadata": md,
		}}})
	}
	events := decodeAll(
		add(1, "a", false),
		add(2, "b", true),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "append", "v": "x", "c": 2}),
		contLine("y"),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "append", "v": "A", "c": 1}),
		contLine("B"),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "append", "v": "C", "c": 7}),
	)
	if got := visibleText(events); got != "ABC" {
		t.Fatalf("visible text %q", got)
	}
}
