package webtext

import (
	"encoding/xml"
	"strings"
	"testing"
)

// rawSVGAnswer is a reply that writes an SVG directly in prose (no code
// fence), with element names that collide with UI components (title, text)
// or carry attributes (linearGradient, stop, filter).
const rawSVGAnswer = "下面是一份完整的 SVG 动画：\n\n" +
	"<svg xmlns=\"http://www.w3.org/2000/svg\"\n     width=\"100%\" height=\"100%\"\n     viewBox=\"0 0 100 100\">\n" +
	`<title>鹈鹕马戏团</title>` + "\n" +
	`<defs>` + "\n" +
	`  <linearGradient id="sky" x1="0" y1="0" x2="0" y2="1">` + "\n" +
	`    <stop offset="0" stop-color="#123"/>` + "\n" +
	`    <stop offset="1" stop-color="#456"/>` + "\n" +
	`  </linearGradient>` + "\n" +
	`  <filter id="glow"><feGaussianBlur stdDeviation="2"/></filter>` + "\n" +
	`</defs>` + "\n" +
	"\n" +
	`<rect width="100" height="100" fill="url(#sky)"/>` + "\n" +
	`<text x="10" y="20">Circus</text>` + "\n" +
	`<g id="wheel"><circle cx="50" cy="50" r="10"/>` + "\n" +
	`<animateTransform attributeName="transform" type="rotate" from="0 50 50" to="360 50 50" dur="1s" repeatCount="indefinite"/></g>` + "\n" +
	`</svg>` + "\n\n" +
	`保存为 .svg 即可。<badge color="info">提示</badge>`

func TestUICleanKeepsRawSVG(t *testing.T) {
	got, _ := cleanChunks(rawSVGAnswer)
	start, end := strings.Index(got, "<svg"), strings.Index(got, "</svg>")
	if start < 0 || end < 0 {
		t.Fatalf("svg lost:\n%s", got)
	}
	svg := got[start : end+len("</svg>")]
	wantSVG := rawSVGAnswer[strings.Index(rawSVGAnswer, "<svg") : strings.Index(rawSVGAnswer, "</svg>")+len("</svg>")]
	if svg != wantSVG {
		t.Fatalf("svg changed:\n got %q\nwant %q", svg, wantSVG)
	}
	if err := xml.Unmarshal([]byte(svg), new(struct{})); err != nil {
		t.Fatalf("svg is not well-formed: %v", err)
	}
	// UI markup after the SVG is still cleaned.
	if strings.Contains(got, "<badge") || !strings.HasSuffix(got, "保存为 .svg 即可。提示") {
		t.Fatalf("UI tag after the svg not cleaned:\n%s", got)
	}
}

func TestUICleanKeepsRawSVGStreamingSafe(t *testing.T) {
	want, _ := cleanChunks(rawSVGAnswer)
	for cut := 1; cut < len(rawSVGAnswer); cut++ {
		if got, _ := cleanChunks(rawSVGAnswer[:cut], rawSVGAnswer[cut:]); got != want {
			t.Fatalf("cut %d\n got %q\nwant %q", cut, got, want)
		}
	}
	for _, size := range []int{1, 2, 3, 7} {
		var chunks []string
		for i := 0; i < len(rawSVGAnswer); i += size {
			chunks = append(chunks, rawSVGAnswer[i:min(i+size, len(rawSVGAnswer))])
		}
		if got, _ := cleanChunks(chunks...); got != want {
			t.Fatalf("size %d\n got %q\nwant %q", size, got, want)
		}
	}
}

func TestUICleanSVGNestingAndSelfClosing(t *testing.T) {
	in := `<svg><svg x="1"><title>a</title></svg><text x="1">b</text></svg> <badge color="x">c</badge> <svg/> <badge color="x">d</badge>`
	got, _ := cleanChunks(in)
	want := `<svg><svg x="1"><title>a</title></svg><text x="1">b</text></svg> c <svg/> d`
	if got != want {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
}

func TestUICleanSVGInsideCodeFenceUnchanged(t *testing.T) {
	in := "```svg\n<svg>\n<title>a</title>\n</svg>\n```\n<badge color=\"x\">b</badge>"
	got, _ := cleanChunks(in)
	want := "```svg\n<svg>\n<title>a</title>\n</svg>\n```\nb"
	if got != want {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
}

const codeBlockAnswer = "下面是代码：<CodeBlock language=\"svg\" title=\"pelican.svg\">\n" +
	"<svg viewBox=\"0 0 10 10\"><title>t</title><linearGradient id=\"g\"><stop offset=\"0\"/></linearGradient>\n" +
	"<text x=\"1\">hi</text></svg>\n" +
	"</CodeBlock>\n\n" +
	"保存即可。<badge color=\"info\">完成</badge>"

const codeBlockClean = "下面是代码：\n```svg\n" +
	"<svg viewBox=\"0 0 10 10\"><title>t</title><linearGradient id=\"g\"><stop offset=\"0\"/></linearGradient>\n" +
	"<text x=\"1\">hi</text></svg>\n" +
	"```\n\n" +
	"保存即可。完成"

func TestUICleanCodeBlockBecomesFence(t *testing.T) {
	if got, _ := cleanChunks(codeBlockAnswer); got != codeBlockClean {
		t.Fatalf("\n got %q\nwant %q", got, codeBlockClean)
	}
	for cut := 1; cut < len(codeBlockAnswer); cut++ {
		if got, _ := cleanChunks(codeBlockAnswer[:cut], codeBlockAnswer[cut:]); got != codeBlockClean {
			t.Fatalf("cut %d\n got %q\nwant %q", cut, got, codeBlockClean)
		}
	}
	for _, size := range []int{1, 2, 3, 7} {
		var chunks []string
		for i := 0; i < len(codeBlockAnswer); i += size {
			chunks = append(chunks, codeBlockAnswer[i:min(i+size, len(codeBlockAnswer))])
		}
		if got, _ := cleanChunks(chunks...); got != codeBlockClean {
			t.Fatalf("size %d\n got %q\nwant %q", size, got, codeBlockClean)
		}
	}
}

func TestUICleanCodeBlockUnclosedAndNoLanguage(t *testing.T) {
	got, _ := cleanChunks("<CodeBlock>\nx <badge color=\"a\">y</badge>")
	if want := "```\nx <badge color=\"a\">y</badge>\n```"; got != want {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
}

func TestUICleanKeepsUserMarkupInProse(t *testing.T) {
	cases := []string{
		// A raw HTML document: <title> is also a UI component name.
		"<!DOCTYPE html>\n<html lang=\"zh\">\n<head><title>我的页面</title></head>\n<body><div class=\"box\">hi</div></body>\n</html>",
		// MathML.
		"<math><mi>x</mi><mo>=</mo><mn>1</mn></math>",
		// JSX with expression attributes and an unknown component.
		"<Button onClick={() => setOpen(true)} variant=\"primary\">打开</Button>",
		// Android layout XML.
		"<LinearLayout android:orientation=\"vertical\"><TextView android:text=\"@string/hi\"/></LinearLayout>",
		// Self-closing unknown tags and Vue directives.
		"<my-widget v-if=\"show\" :items=\"list\"/> <br/> <img src=\"a.png\"/>",
	}
	for _, in := range cases {
		if got, _ := cleanChunks(in); got != in {
			t.Errorf("changed\n got %q\nwant %q", got, in)
		}
	}
}

func TestUICleanCountsTagsByName(t *testing.T) {
	var u uiCleaner
	_ = u.Push("a<badge color=\"x\">b</badge> <LinearLayout a=\"1\"></LinearLayout> <CodeBlock language=\"go\">\nx\n</CodeBlock> <svg><title>t</title></svg>")
	_ = u.Flush()
	if u.Tags["badge"] != 1 || u.Tags["codeblock"] != 1 || len(u.Tags) != 2 {
		t.Fatalf("Tags = %v", u.Tags)
	}
	if u.Unknown["linearlayout"] != 1 || u.Unknown["title"] != 0 || len(u.Unknown) != 1 {
		t.Fatalf("Unknown = %v", u.Unknown)
	}
	for i := 0; i < maxUnknownTagNames+10; i++ {
		countTag(&u.Unknown, strings.Repeat("x", i+1), maxUnknownTagNames)
	}
	if len(u.Unknown) > maxUnknownTagNames {
		t.Fatalf("unknown names not bounded: %d", len(u.Unknown))
	}
}

func TestTagStatsAggregateBounded(t *testing.T) {
	st := &tagStatsState{removed: map[string]int64{}, unknown: map[string]int64{}}
	st.add(map[string]int{"badge": 2}, map[string]int{"div": 1})
	st.add(map[string]int{"badge": 1}, nil)
	for i := 0; i < maxTagStatNames+5; i++ {
		st.add(nil, map[string]int{strings.Repeat("y", i+1): 1})
	}
	removed, unknown := st.snapshot()
	if removed["badge"] != 3 || unknown["div"] != 1 || unknown["(other)"] == 0 || len(unknown) > maxTagStatNames+1 {
		t.Fatalf("removed=%v unknown size=%d other=%d", removed, len(unknown), unknown["(other)"])
	}
}

// dilOffAnswer mirrors an answer with DIL markup off (supports_dil_v2=false):
// private-use markers and a :::writing block holding unfenced HTML.
const dilOffAnswer = "The **entity[\"point_of_interest\",\"Eiffel Tower\",\"Paris, France\"]** is famous.citeturn1search0turn1search3\n\n" +
	"image_group{\"layout\":\"carousel\",\"query\":[\"Eiffel Tower\"]}\n\n" +
	"Tickets: urlOfficial Sitehttps://www.toureiffel.paris/en and urlReportturn1search2\n\n" +
	":::writing{variant=\"document\" title=\"Email\" id=\"58321\"}\n" +
	"<html><head><title>Order</title></head>\n" +
	"<body><table><tr><td><box>x</box></td></tr></table></body></html>\n" +
	":::\n\n" +
	"HTML 中的 <title> 标签定义网页标题。"

const dilOffClean = "The **Eiffel Tower** is famous.\n\n" +
	"\n\n" +
	"Tickets: [Official Site](https://www.toureiffel.paris/en) and Report\n\n" +
	"<html><head><title>Order</title></head>\n" +
	"<body><table><tr><td><box>x</box></td></tr></table></body></html>\n" +
	"\n" +
	"HTML 中的 <title> 标签定义网页标题。"

func TestUICleanDILOffMarkersAndWritingBlocks(t *testing.T) {
	if got, _ := cleanChunks(dilOffAnswer); got != dilOffClean {
		t.Fatalf("\n got %q\nwant %q", got, dilOffClean)
	}
	for cut := 1; cut < len(dilOffAnswer); cut++ {
		if got, _ := cleanChunks(dilOffAnswer[:cut], dilOffAnswer[cut:]); got != dilOffClean {
			t.Fatalf("cut %d\n got %q\nwant %q", cut, got, dilOffClean)
		}
	}
}

func TestUICleanGenericNamesNeedAttributesOrComponent(t *testing.T) {
	cases := map[string]string{
		"1. **<title> 标签**":                       "1. **<title> 标签**",
		"see <cite>Book</cite>":                   "see <cite>Book</cite>",
		"a <title size=\"2xl\">Weather</title> b": "a Weather b",
		"<badge>v</badge>":                        "v",
	}
	for in, want := range cases {
		if got, _ := cleanChunks(in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}
