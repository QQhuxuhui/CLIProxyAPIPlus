package webtext

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func intPtr(v int) *int { return &v }

func zipConfig(maxImages int) config.WebTextConfig {
	return config.WebTextConfig{MaxImages: maxImages}
}

func imageURLs(t *testing.T, n int) []string {
	t.Helper()
	urls := make([]string, 0, n)
	for i := 0; i < n; i++ {
		urls = append(urls, testImageURL(t, uint8(i+1)))
	}
	return urls
}

// responsesBody is a Responses request with the images in one user message,
// plus optional extra top-level JSON members (for example `"tools":[...]`).
func responsesBody(urls []string, extra string) []byte {
	body := string(imageBody(urls...))
	if extra != "" {
		body = strings.TrimSuffix(body, "}") + "," + extra + "}"
	}
	return []byte(body)
}

func chatImageParts(urls []string) string {
	parts := make([]string, 0, len(urls)+1)
	for _, u := range urls {
		parts = append(parts, fmt.Sprintf(`{"type":"image_url","image_url":{"url":%q}}`, u))
	}
	parts = append(parts, `{"type":"text","text":"what are these?"}`)
	return strings.Join(parts, ",")
}

func TestPlanImages(t *testing.T) {
	urls := imageURLs(t, 5)
	function := `"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`
	cases := []struct {
		name   string
		cfg    config.WebTextConfig
		source string
		body   []byte
		zip    bool
	}{
		{"within the inline limit", zipConfig(5), formatResponses, responsesBody(urls, ""), false},
		{"above the inline limit", zipConfig(3), formatResponses, responsesBody(urls, ""), true},
		{"repeated image counts once", zipConfig(3), formatResponses, responsesBody(append(urls[:3:3], urls[0], urls[1]), ""), false},
		{"images off", zipConfig(0), formatResponses, responsesBody(urls, ""), false},
		{"zip off", config.WebTextConfig{MaxImages: 3, ZipMaxImages: intPtr(0)}, formatResponses, responsesBody(urls, ""), false},
		{"zip limit not above the inline limit", config.WebTextConfig{MaxImages: 3, ZipMaxImages: intPtr(3)}, formatResponses, responsesBody(urls, ""), false},
		{"above the zip limit", config.WebTextConfig{MaxImages: 3, ZipMaxImages: intPtr(4)}, formatResponses, responsesBody(urls, ""), false},
		{"active function tool", zipConfig(3), formatResponses, responsesBody(urls, function), false},
		{"active custom tool", zipConfig(3), formatResponses, responsesBody(urls, `"tools":[{"type":"custom","name":"exec"}]`), false},
		{"active namespace tool", zipConfig(3), formatResponses, responsesBody(urls, `"tools":[{"type":"namespace","name":"ns","tools":[{"type":"function","name":"lookup"}]}]`), false},
		{"tool_choice none", zipConfig(3), formatResponses, responsesBody(urls, function+`,"tool_choice":"none"`), true},
		{"allowed_tools leaves none active", zipConfig(3), formatResponses, responsesBody(urls, function+`,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}`), true},
		{"built-in tool only", zipConfig(3), formatResponses, responsesBody(urls, `"tools":[{"type":"web_search"}]`), true},
		{"unsupported history item", zipConfig(3), formatResponses, responsesBody(urls, "")[:0], false},
		{"chat user images", zipConfig(3), formatOpenAI, []byte(`{"messages":[{"role":"user","content":[` + chatImageParts(urls) + `]}]}`), true},
		{"chat within the limit", zipConfig(5), formatOpenAI, []byte(`{"messages":[{"role":"user","content":[` + chatImageParts(urls) + `]}]}`), false},
		{"chat assistant images are dropped", zipConfig(3), formatOpenAI, []byte(`{"messages":[{"role":"assistant","content":[` + chatImageParts(urls) + `]},{"role":"user","content":"hi"}]}`), false},
		{"chat function tool", zipConfig(3), formatOpenAI, []byte(`{"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":[` + chatImageParts(urls) + `]}]}`), false},
		{"chat tool_choice none", zipConfig(3), formatOpenAI, []byte(`{"tool_choice":"none","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":[` + chatImageParts(urls) + `]}]}`), true},
		{"claude source", zipConfig(3), formatClaude, responsesBody(urls, ""), false},
		{"text request", zipConfig(3), formatResponses, []byte(`{"input":"hello"}`), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := PlanImages(tc.cfg, testAlias, tc.source, tc.body)
			if plan.Zip != tc.zip {
				t.Fatalf("Zip = %t, want %t", plan.Zip, tc.zip)
			}
			if plan.MaxImages != tc.cfg.MaxImages || plan.ZipMaxImages != tc.cfg.EffectiveZipMaxImages() || plan.ZipMaxBytes != tc.cfg.EffectiveZipMaxBytes() {
				t.Fatalf("limits = %+v", plan)
			}
		})
	}
}

// The Chat plan counts exactly the images the real translator carries into
// Build: unmatched, duplicate and stale tool results are dropped by it.
func TestPlanImagesChatMatchesBuild(t *testing.T) {
	urls := imageURLs(t, 8)
	toolImage := func(u string) string {
		return fmt.Sprintf(`[{"type":"image_url","image_url":{"url":%q}}]`, u)
	}
	call := func(id string) string {
		return fmt.Sprintf(`{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"lookup","arguments":"{}"}}]}`, id)
	}
	result := func(id, u string) string {
		return fmt.Sprintf(`{"role":"tool","tool_call_id":%q,"content":%s}`, id, toolImage(u))
	}
	user := func(us ...string) string {
		return `{"role":"user","content":[` + chatImageParts(us) + `]}`
	}
	cases := []struct {
		name     string
		messages []string
	}{
		{"user images only", []string{user(urls[:4]...)}},
		{"orphan tool result", []string{result("call_x", urls[4]), user(urls[:3]...)}},
		{"matched tool result", []string{user("data:image/png;base64,AAAA")[:0] + user(urls[0]), call("call_1"), result("call_1", urls[4]), user(urls[1:3]...)}},
		{"duplicate tool result", []string{user(urls[0]), call("call_1"), result("call_1", urls[4]), result("call_1", urls[5]), user(urls[1:3]...)}},
		{"stale tool result after a normal message", []string{user(urls[0]), call("call_1"), user(urls[1]), result("call_1", urls[4]), user(urls[2:4]...)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := []byte(`{"tool_choice":"none","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"messages":[` + strings.Join(tc.messages, ",") + `]}`)
			translated := sdktranslator.TranslateRequest(sdktranslator.FromString(formatOpenAI), sdktranslator.FormatCodex, testAlias, original, false)
			counted, ok := countRequestImages(gjson.ParseBytes(translated))
			if !ok {
				t.Fatal("translated request is not countable")
			}
			// Limit 1: every request with two or more images is a zip request.
			plan := PlanImages(zipConfig(1), testAlias, formatOpenAI, original)
			if plan.Zip != (counted > 1) {
				t.Fatalf("plan.Zip = %t with %d translated images", plan.Zip, counted)
			}
			req, errBuild := Build(BuildOptions{SourceFormat: formatOpenAI, Original: original, Body: translated, GatewayStatus: 529,
				MaxImages: plan.MaxImages, ZipImages: true, ZipMaxImages: plan.ZipMaxImages, ZipMaxBytes: plan.ZipMaxBytes})
			if errBuild != nil {
				t.Fatal(errBuild)
			}
			if got := len(archiveNames(t, req.Archive)); got != counted {
				t.Fatalf("Build packed %d images, the plan counted %d", got, counted)
			}
		})
	}
}

func archiveNames(t *testing.T, file *webimage.InputFile) []string {
	t.Helper()
	if file == nil {
		return nil
	}
	reader, errOpen := zip.NewReader(bytes.NewReader(file.Data), int64(len(file.Data)))
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	names := make([]string, 0, len(reader.File))
	for _, entry := range reader.File {
		names = append(names, entry.Name)
	}
	return names
}

func zipBuild(t *testing.T, body []byte, maxImages int) (*Request, error) {
	t.Helper()
	return Build(BuildOptions{SourceFormat: formatResponses, Body: body, GatewayStatus: 529, MaxImages: maxImages, ZipImages: true, ZipMaxImages: 300, ZipMaxBytes: 50 << 20})
}

func TestBuildZipArchive(t *testing.T) {
	urls := imageURLs(t, 4)
	// The second image is repeated: it is packed once.
	req, errBuild := zipBuild(t, responsesBody([]string{urls[0], urls[1], urls[1], urls[2], urls[3]}, ""), 3)
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	if req.Archive == nil || req.Archive.Filename != "images.zip" || req.Archive.MIMEType != "application/zip" || len(req.Images) != 0 {
		t.Fatalf("archive = %+v images = %d", req.Archive, len(req.Images))
	}
	want := []string{"Image #1.png", "Image #2.png", "Image #3.png", "Image #4.png"}
	if got := archiveNames(t, req.Archive); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("archive files = %v", got)
	}
	reader, _ := zip.NewReader(bytes.NewReader(req.Archive.Data), int64(len(req.Archive.Data)))
	first, _ := reader.File[0].Open()
	var stored bytes.Buffer
	_, _ = stored.ReadFrom(first)
	raw, _ := base64.StdEncoding.DecodeString(strings.SplitN(urls[0], ",", 2)[1])
	if !bytes.Equal(stored.Bytes(), raw) || reader.File[0].Method != zip.Store {
		t.Fatal("the original image bytes must be stored unchanged")
	}

	if req.Messages[0].Role != RoleSystem || !strings.Contains(req.Messages[0].Text, `"Image #1" to "Image #4"`) {
		t.Fatalf("system text has no image note: %q", req.Messages[0].Text)
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != RoleUser || !strings.Contains(last.Text, "[Image #1]\n[Image #2]\n[Image #2]\n[Image #3]\n[Image #4]\nwhat is this?") || strings.Contains(last.Text, "images.zip") {
		t.Fatalf("user text = %q", last.Text)
	}

	msgs := req.WebMessages(webimage.UploadedRef{Attachment: map[string]any{"id": "file_zip", "name": "images.zip"}})
	lastMsg := msgs[len(msgs)-1]
	content := lastMsg["content"].(map[string]any)
	if content["content_type"] != "text" || len(content["parts"].([]any)) != 1 {
		t.Fatalf("a file attachment must keep the text content: %+v", content)
	}
	attachments := lastMsg["metadata"].(map[string]any)["attachments"].([]any)
	if len(attachments) != 1 || attachments[0].(map[string]any)["id"] != "file_zip" {
		t.Fatalf("attachments = %+v", attachments)
	}
}

func TestBuildZipRejections(t *testing.T) {
	urls := imageURLs(t, 5)
	// Active client tools: rejected with the inline limit in the message.
	_, errTools := zipBuild(t, responsesBody(urls, `"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`), 3)
	wantUnsupportedInput(t, errTools)
	if !strings.Contains(errTools.Error(), "more than 3 images") {
		t.Fatalf("tool rejection = %v", errTools)
	}
	// Above the zip image limit.
	_, errCount := Build(BuildOptions{SourceFormat: formatResponses, Body: responsesBody(urls, ""), GatewayStatus: 529, MaxImages: 3, ZipImages: true, ZipMaxImages: 4, ZipMaxBytes: 50 << 20})
	wantUnsupportedInput(t, errCount)

	sizes := 0
	for _, u := range urls {
		raw, _ := base64.StdEncoding.DecodeString(strings.SplitN(u, ",", 2)[1])
		sizes += len(raw)
	}
	fits, errFits := Build(BuildOptions{SourceFormat: formatResponses, Body: responsesBody(urls, ""), GatewayStatus: 529, MaxImages: 3, ZipImages: true, ZipMaxImages: 300, ZipMaxBytes: 1 << 20})
	if errFits != nil {
		t.Fatal(errFits)
	}
	archiveSize := len(fits.Archive.Data)
	for _, tc := range []struct {
		name  string
		limit int
		ok    bool
	}{
		{"archive exactly at the limit", archiveSize, true},
		{"archive one byte over", archiveSize - 1, false},
		{"image bytes fit but the zip directory does not", sizes, false},
		{"second image exceeds the byte budget", sizes / len(urls), false},
	} {
		_, errSize := Build(BuildOptions{SourceFormat: formatResponses, Body: responsesBody(urls, ""), GatewayStatus: 529, MaxImages: 3, ZipImages: true, ZipMaxImages: 300, ZipMaxBytes: tc.limit})
		if tc.ok != (errSize == nil) {
			t.Fatalf("%s: err = %v", tc.name, errSize)
		}
		if errSize != nil {
			wantUnsupportedInput(t, errSize)
			if !strings.Contains(errSize.Error(), "zip size limit") {
				t.Fatalf("%s: err = %v", tc.name, errSize)
			}
		}
	}
}

// A large image is rejected from its encoded length, before it is decoded.
func TestZipByteBudgetChecksBeforeDecoding(t *testing.T) {
	collector := &imageCollector{max: 10, decode: true, zip: true, budget: 1024}
	// Not valid base64: reaching the decoder would report "not valid base64".
	block := gjson.Parse(`{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat("!", 4096) + `"}`)
	_, errAdd := collector.add(block)
	if errAdd == nil || !strings.Contains(errAdd.Error(), "zip size limit") {
		t.Fatalf("err = %v", errAdd)
	}
}

// The plan uses the client request; Build uses the request after request
// interceptors and payload rules.
func TestBuildZipWhenTheRequestWasRewritten(t *testing.T) {
	urls := imageURLs(t, 2)
	// Images removed: sent as plain text.
	removed, errRemoved := zipBuild(t, []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`), 3)
	if errRemoved != nil || removed.Archive != nil || len(removed.Images) != 0 {
		t.Fatalf("archive = %v err = %v", removed.Archive, errRemoved)
	}
	if strings.Contains(removed.Messages[0].Text, "Image #1") {
		t.Fatal("no image note without images")
	}
	// Fewer images than the inline limit: still packed.
	fewer, errFewer := zipBuild(t, responsesBody(urls, ""), 3)
	if errFewer != nil || len(archiveNames(t, fewer.Archive)) != 2 {
		t.Fatalf("archive = %v err = %v", fewer.Archive, errFewer)
	}
	// Images added to a request planned as inline: rejected as before.
	_, errAdded := Build(BuildOptions{SourceFormat: formatResponses, Body: responsesBody(imageURLs(t, 4), ""), GatewayStatus: 529, MaxImages: 3})
	wantUnsupportedInput(t, errAdded)
	// An active tool added to a zip request: rejected.
	_, errTool := zipBuild(t, responsesBody(imageURLs(t, 4), `"tools":[{"type":"custom","name":"exec"}]`), 3)
	wantUnsupportedInput(t, errTool)
	// An active tool removed from a request planned as inline: rejected as before.
	_, errInline := Build(BuildOptions{SourceFormat: formatResponses, Body: responsesBody(imageURLs(t, 4), ""), GatewayStatus: 529, MaxImages: 3})
	wantUnsupportedInput(t, errInline)
}

// The image plan pinned on the logical request wins over a later config.
func TestPreparedRequestKeepsThePinnedImagePlan(t *testing.T) {
	wt := webTextConfig(defaultCandidate())
	wt.MaxImages = 3
	h := newHarness(t, wt)
	body := string(responsesBody(imageURLs(t, 5), ""))
	ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
	req, opts := h.request(sdktranslator.FromString(formatResponses), body, false)
	first, errFirst := h.exec.prepare(ctx, req, opts)
	if errFirst != nil || first.web.Archive == nil {
		t.Fatalf("archive = %v err = %v", first, errFirst)
	}
	// Reload: zip off and a lower inline limit. The same logical request
	// keeps its plan; a new one follows the new config.
	h.cfg.WebText.ZipMaxImages = intPtr(0)
	h.cfg.WebText.MaxImages = 1
	again, errAgain := h.exec.prepare(ctx, req, opts)
	if errAgain != nil || again.web.Archive == nil {
		t.Fatalf("the pinned plan was not kept: %v", errAgain)
	}
	_, errNew := h.exec.prepare(cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2), req, opts)
	wantUnsupportedInput(t, errNew)
}
