package webtext

import (
	"strings"
	"testing"
)

// liveUIAnswer is a shortened answer from live ChatGPT web captures
// (2026-12-08): nested UI components indented by depth, a template loop,
// self-closing components with JSON-like attributes, an <Entity/> and a badge
// right after CJK text.
const liveUIAnswer = "上海今天比较阴冷。\n\n## 上海今日天气\n\n" +
	"<box border radius=\"2xl\" padding={3} gap={3}>\n" +
	"  <row align=\"center\" justify=\"between\">\n" +
	"    <box gap={1}>\n" +
	"      **上海 · 12月8日**\n" +
	"      <title size=\"2xl\" tabularNums>10°C</title>\n" +
	"      <text color=\"secondary\" size=\"sm\">阴天，局部有雨</text>\n" +
	"    </box>\n" +
	"    <icon name=\"cloud-drizzle\" size=\"3xl\" color=\"#7895B5\"/>\n" +
	"  </row>\n" +
	"  <grid columns={2} gap={3}>\n" +
	"    <grid-item>\n" +
	"      <text color=\"secondary\" size=\"xs\">今日最高</text>\n" +
	"      **11°C**\n" +
	"    </grid-item>\n" +
	"  </grid>\n" +
	"  <divider color=\"subtle\"/>\n" +
	"  **今晚逐小时天气**\n" +
	"  {#each [{t:\"19:00\",w:\"多云\"},{t:\"20:00\",w:\"有雨\"}] as h}\n" +
	"    <row align=\"center\">\n" +
	"      <text color=\"secondary\" width=\"52px\" tabularNums>{h.t}</text>\n" +
	"      **{h.w}**\n" +
	"    </row>\n" +
	"  {/each}\n" +
	"  <text color=\"secondary\" size=\"xs\">数据来源：中国天气网。</text>\n" +
	"</box>\n\n" +
	"<row align=\"center\" gap={2}>\n" +
	"  <badge color=\"success\">适合短途出行</badge>\n" +
	"</row>\n\n" +
	"- <icon name=\"coffee\" color=\"success\" inline/> **喝咖啡：** 很合适。\n\n" +
	"**<Entity value=\"Apple Inc.\" category=\"company\" disambig=\"美国科技公司\"/>（AAPL）**\n\n" +
	"<AsyncImageGroup query={[\"冬季城市休闲穿搭 男士 羊毛大衣 围巾\",\"冬季女士通勤穿搭 长款羽绒服 针织毛衣\",\"冬季休闲穿搭 防水短靴 雨伞\"]} aspectRatio=\"5:4\" layout=\"carousel\"/>\n\n" +
	"我<badge color=\"warning\">暂未获取</badge>请稍后重试。<Cite refs={[\"turn1search0\",\"turn1search1\"]}/>\n\n" +
	"示例：`<badge color=\"x\">` 保留。\n\n```html\n<box gap={1}>\n  <badge color=\"info\">code</badge>\n</box>\n```\n"

const liveUIClean = "上海今天比较阴冷。\n\n## 上海今日天气\n\n" +
	"**上海 · 12月8日**\n10°C\n阴天，局部有雨\n今日最高\n**11°C**\n**今晚逐小时天气**\n数据来源：中国天气网。\n\n" +
	"适合短途出行\n\n" +
	"-  **喝咖啡：** 很合适。\n\n" +
	"**Apple Inc.（AAPL）**\n\n\n" +
	"我暂未获取请稍后重试。\n\n" +
	"示例：`<badge color=\"x\">` 保留。\n\n```html\n<box gap={1}>\n  <badge color=\"info\">code</badge>\n</box>\n```\n"

func cleanChunks(chunks ...string) (string, int) {
	var u uiCleaner
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString(u.Push(c))
	}
	b.WriteString(u.Flush())
	return b.String(), u.Removed
}

func TestUICleanLiveComponents(t *testing.T) {
	got, removed := cleanChunks(liveUIAnswer)
	if got != liveUIClean {
		t.Fatalf("cleaned\n got %q\nwant %q", got, liveUIClean)
	}
	if removed == 0 {
		t.Fatal("no tags counted")
	}
}

// The result does not depend on how the stream is cut.
func TestUICleanLiveComponentsStreamingSafe(t *testing.T) {
	text := liveUIAnswer
	for cut := 1; cut < len(text); cut++ {
		if got, _ := cleanChunks(text[:cut], text[cut:]); got != liveUIClean {
			t.Fatalf("cut %d\n got %q\nwant %q", cut, got, liveUIClean)
		}
	}
	for _, size := range []int{1, 2, 3, 5, 7, 13} {
		var chunks []string
		for i := 0; i < len(text); i += size {
			chunks = append(chunks, text[i:min(i+size, len(text))])
		}
		if got, _ := cleanChunks(chunks...); got != liveUIClean {
			t.Fatalf("size %d\n got %q\nwant %q", size, got, liveUIClean)
		}
	}
}

func TestUICleanKnownTagsCaseAndForms(t *testing.T) {
	cases := map[string]string{
		"a<BADGE COLOR=\"info\">x</Badge>b":    "axb",
		"天气<badge color=\"info\">晴</badge>":    "天气晴",
		"<Grid-Item>v</GRID-ITEM>":             "v",
		"x <icon name=\"a\" />y":               "x y",
		"<StockChart ticker=\"AAPL\"/>":        "",
		"List<Text> and Vec<Box> stay":         "List<Text> and Vec<Box> stay",
		"<entity value='Beijing'/>是首都":         "Beijing是首都",
		"keep <div>html</div> and <file> text": "keep <div>html</div> and <file> text",
	}
	for in, want := range cases {
		if got, _ := cleanChunks(in); got != want {
			t.Fatalf("%q: got %q want %q", in, got, want)
		}
	}
}

// Indentation outside a UI component keeps its Markdown meaning: an indented
// code block and nested list content are emitted unchanged.
func TestUICleanIndentationOutsideComponentsKept(t *testing.T) {
	cases := []string{
		"Example:\n\n    <badge/>code\n",
		"- item\n\n    continued\n",
		"text\n  \n  \nmore",
		"  indented paragraph",
	}
	for _, in := range cases {
		if got, _ := cleanChunks(in); got != in {
			t.Fatalf("%q: got %q", in, got)
		}
	}
	// A blank line ends an unclosed component: later indentation is kept.
	in := "<box gap={1}>\n  inside\n\n    code\n"
	want := "inside\n\n    code\n"
	if got, _ := cleanChunks(in); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
